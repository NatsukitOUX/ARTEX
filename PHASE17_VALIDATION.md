# Phase 17: recovery holds, operator assessments, and suite repair

## Decision and scope

**NO-GO for restricted local task-selector integration. Phase 17 is incomplete.**

This change provides stronger restart containment, an authenticated operator assessment workflow, a real panel SIGKILL recovery test for persisted state, and fixes for the PostgreSQL server-suite timeout. It does **not** implement safe retries or complete execution provenance, and it does **not** prove the six requested live execution restart checkpoints. The general task selector remains unchanged. No live OpenAI inference or production target was used; inference tests used mock Responses/OAuth servers, and worker HTTP tests used isolated synthetic targets.

Do not interpret the successful Phase 16 regression, a human assessment, database uniqueness, or idempotent traffic ingestion as exactly-once external execution.

## Exact changed files

Production:

- `db/migrations/0035_chatgpt_plan_reconciliation.sql`
- `db/chatgpt_plan_reconciliation.go`
- `db/chatgpt_plan_action_recovery.go`
- `server/chatgpt_plan_reconciliation.go`
- `server/chatgpt_plan.go`
- `server/server.go`
- `server/manager.go`
- `enrich/enrich.go`
- `web/src/app/(main)/system/intercept/reconciliation/page.tsx`
- `web/src/app/(main)/system/intercept/approvals/page.tsx`

Tests and validation:

- `db/chatgpt_plan_reconciliation_test.go`
- `server/chatgpt_plan_reconciliation_test.go`
- `server/phase17_panel_process_test.go`
- `server/handler_cache_test.go`
- `server/chatgpt_plan_guarded_test.go`
- `server/chatgpt_plan_test.go`
- `PHASE17_VALIDATION.md`

## Recovery behavior

Migration 0035 adds a durable `chatgpt_plan_recovery_holds(task_id, held_at)` row. Before restoring runtime activity, the panel records a hold for every nonterminal task with a persisted Plan authorization, including tasks interrupted before their first dispatch. Admission and resume use the existing common reconciliation check, extended to recognize these holds. An error persisting/checking the hold also pauses the task. Approval rows are not changed by this operation.

The pre-dispatch transaction now rejects a recovery hold, revoked or expired consent, changed account ownership, profile/model mismatch, missing subscription scopes, empty tokens, and expired access credentials. It still serializes dispatches on the task row and keeps the original `(task_id, intent_id)` journal marker. Expired credentials fail closed at dispatch; this callback does not silently refresh them. Ordinary tasks without a Plan binding retain their existing path.

This is containment, not resumable execution. A recovered guarded task stays blocked even if the operator believes its action was not executed. There is no supported hold-clearing route or automatic replay.

## Actual OS-process evidence

`TestPhase17PanelProcessRecovery` runs the built **`cmd/artex` executable**, not a second in-memory engine or a Go test helper pretending to be the panel. It uses a rootless Podman container, the real authenticated runner, a disposable PostgreSQL instance, and an internal Podman network. The actual panel must log that its isolation self-test passed and that it connected to the runner. No isolation escape flag is set.

Final run on December 10, 2026:

```text
actual cmd/artex PID 271254 -> SIGKILL exit 137 -> PID 271630
preserved pending/denied/allowed decisions and recovery holds
[{1 1 pending} {2 2 denied} {3 3 allowed}]
PASS (7.208s package duration)
```

The test seeds three task/approval states before panel startup; the allowed case also has a pre-dispatch marker. After readiness, it checks persisted decisions and paused/held tasks, sends SIGKILL, waits for exit 137, starts the container again, requires a different nonzero process PID, and checks the same state. **No HTTP side effect occurs in this test.** It does not measure target duplicates or preserve a live approval waiter. A preliminary host launch correctly refused startup because the host user could not isolate executor credentials; the successful test used container root with the normal executor privilege drop instead of disabling isolation.

### Six requested live checkpoints

| Checkpoint | Result and precise limit |
| --- | --- |
| Before human approval | Not exercised as a live model checkpoint. The new hold covers a restored Plan binding before any journal marker; database tests exercise that guard. |
| While approval is pending | Persisted pending status survived actual panel SIGKILL/restart. The row was seeded, not produced by a live blocked `HandleAsk`; full checkpoint remains unproven. |
| After approval, before execution | Seeded allowed status and a journal marker survived actual restart, with execution held. Exact live boundary remains unproven. |
| After HTTP side effect, before acknowledgement | Not exercised with process termination. There is no durable runner execution identity/receipt to reconcile against the target operation. |
| After ingestion, before evidence binding | Not exercised with process termination. Existing scoped ingestion restart/idempotency and evidence transaction tests passed separately. |
| After finding creation and evidence binding | The Phase 16 real Podman/model fixture passed through finding binding and goal proof, but this completed trace was not subjected to a panel process restart. |

The executable intentionally has no mock Plan task-admission route: `guardedLocalPlanProviderForTaskFixture` and the fixed HTTP fixture tool are available only to package tests. Full live checkpoints require a test-only executable admission/control harness and external fixture processes that survive panel death. Adding an ordinary provider registration or resubmitting a lost model conversation would bypass the gate rather than validate recovery; neither was done.

## Operator assessment workflow

The existing approvals page links to `/system/intercept/reconciliation`. An operator enters a task ID and sees dispatch markers, available task approval/tool-call audits, and the first 100 task findings with evidence bindings and integrity metadata. These are explicitly described as **task-related records, not an established per-action lineage**.

Authenticated API:

- `GET /api/chatgpt-plan/tasks/{id}/actions`
- `POST /api/chatgpt-plan/tasks/{id}/actions/{intent}/assessment`

Both routes use ARTEX's real route permission/session checks. The account owner and authorization actor must match the authenticated subject. The server derives actor and session version from the current session; JSON cannot supply them. Unknown fields, invalid outcomes, missing justification, foreign task access, stale sessions, and repeated assessments are rejected. Revoking consent does not prevent the owning operator from investigating past effects, but never authorizes more execution.

Allowed assessments are `confirmed_completed`, `confirmed_not_executed`, and `uncertain` (the UI default). They are human assertions, not runner-confirmed results. Migration 0035 persists actor, session version, outcome, justification, and database timestamp. A unique task/intent key gives one winner under concurrent decisions; an update trigger rejects changing the recorded assessment. The original action journal is not modified. Existing task-deletion cascades remain in force; this is not an audit archive that survives authorized task deletion or privileged database administration.

**Retry is unavailable for every assessment.** Responses always report `retry_allowed=false`; the panel does not change approvals, queue work, release holds, or verify findings. A future retry must be a new linked attempt with fresh task/account/session consent and applicable scope/approval checks, with a durable admission fence. This release does not provide that capability. An uncertain assessment cannot currently be superseded through this API.

## Provenance status and blocker

No complete immutable execution-lineage schema or verifier was added. Migration 0035 is a recovery/assessment schema only. Existing persisted pieces are:

| Piece | Existing evidence / missing relationship |
| --- | --- |
| Task, ARTEX actor, Plan account, consent | Task-bound run authorization persists IDs, actor, model, expiry/revocation; credentials are not copied into review records. |
| Planner intent / action | Journal stores task and intent, but lacks exact model/tool-call and approval foreign keys. |
| Model/tool-call and human decision | Approval audits can contain tool IDs and decision details; the dispatch does not bind that exact audit. Ambiguous SDK hook correlation must not be guessed. |
| Runner execution | No durable execution ID, acceptance record, or acknowledgement record. |
| Worker / proxy | Workers and proxies are reused within a task; capabilities authenticate task ownership, not individual executions. Background traffic cannot safely be attributed to the next foreground action. |
| HTTP exchange | Scoped owner row proves task ownership and completeness, not the originating runner execution. |
| Finding / binding / integrity | Existing transactional finding/binding IDs and content-addressed snapshots persist; task ownership and request/response body digests are checked. |

A client-provided execution ID, timestamp correlation, or a successful curl result would not repair these missing links. Safe completion needs trusted, durable runner admission plus execution-specific capture attribution (including concurrent/background-process isolation), then a transactionally validated finding lineage. This requires changes to the runner/proxy protocol and execution lifecycle, not only new nullable database columns.

**The requested rejection of every missing/incomplete execution lineage is not implemented in the existing Phase 16 `report_finding` / `prove_goal` path.** That path still validates Phase 15 task-owned traffic and binding integrity, not the stronger Phase 17 execution chain. It remains a mock-only task fixture, and this is a blocking reason for the no-go decision. The new operator workflow cannot declare lineage complete or turn an assessment into verified evidence. Task B still cannot bind Task A's scoped traffic.

## Duplicate execution and negative tests

- Twelve concurrent dispatch attempts for one task/intent: exactly one journal insertion succeeds; the others fail closed. This measures dispatch admission, not external exactly-once behavior.
- Twelve concurrent operator assessments: exactly one insertion succeeds. Repeated or updated assessments are rejected. The hold and original journal remain intact; no assessment path invokes the runner.
- Missing/foreign actor, forged JSON identity, unsupported `retry` outcome, blank justification, foreign task access, and revoked ARTEX session: rejected by database/API tests.
- Revoked consent, expired access token, changed account owner, and restart hold before dispatch: no journal insertion and no dispatch authorization.
- Pending, denied, and allowed approval statuses are preserved by recovery; the actual process test verifies persisted states as described above.
- Phase 16 combined fixture: target counter **0 while pending, 1 after approval and completion, still 1 after negative probes**. Task `1`, intent `3`, finding node `4`, finding `1`, approval `1`, exchange `scoped-a83083f39830e76263e8b8aefcb7a5f8`, binding `1`. Request-body SHA-256 `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`; response-body SHA-256 `a09847824a946d083bfc0d02ef86657db159dbaa61ab23f809790dcc69119fd9`. Task B binding was rejected. These are disposable fixture IDs, not complete lineage.
- Existing mock provider tests passed for revoked consent, expired credentials/refresh failures, quota/authentication termination, provider interruption, incomplete tool-call streams, and absence of unauthorized fallback. These were not all repeated at OS restart boundaries.
- Real Podman containment, worker timeout/termination, scoped capture, unavailable ingestion, denied destinations, idempotent recording and cross-task evidence tests passed. Phase 11 UID/capability/read-only-root/network restrictions and Phase 15 ownership protections were not relaxed.

## PostgreSQL suite timeout investigation

The retained Phase 16 log `/tmp/phase16-server-pg-current.log` showed the 12-minute deadline firing while `TestRewriteRulesCRUD` had been running for only six seconds. Its active stack was in `net/http.(*ServeMux).registerErr` through `Server.apiRoutes` / `Handler`, not waiting on a PostgreSQL lock. The dump had **1,430 goroutines, including 1,328 enrichment workers**.

A fresh disposable PostgreSQL baseline reproduced the timeout at **720.398 seconds** in `TestRewriteRulesRequireAuth`, with **1,426 goroutines, including 1,324 enrichment workers**. This ruled out a single stuck CRUD test as the explanation. The identified defects were:

1. `Manager.Close` never closed its enrichment engine, leaking four workers per fixture. It now closes and joins them before closing the database, outside `m.mu` so an active probe can finish a proxy-address lookup. Enrichment stops taking queued work on close and closes idle HTTP connections.
2. Repeated `Server.Handler()` calls rebuilt the entire route table. `sync.Once` now caches the immutable handler graph. Session and authorization decisions remain live per request; the regression checks concurrent initialization, zero allocations on cached access, and rejection of a revoked session by the same handler.
3. Three OAuth/guarded server fixtures started uncancelled background server loops. They now cancel and join server work before closing their manager.

With these fixes, the **full server suite passed in 561.144 seconds (9m21s), with the original `-timeout=12m`**. `TestRewriteRulesCRUD` took 2.75 seconds. No tests were removed or moved out to conceal a timeout. The largest individual test was the existing 512 MiB upload boundary fixture (13.24s); DNS/HTTP refusal and timing-coordinator fixtures also contribute cumulative runtime. Rootless forwarding, compilation, and concurrent host workloads add variability, so the timings are observations, not a statistically controlled benchmark. The worker leak and repeated route registration are established defects; their individual timing contributions were not isolated.

Expected local runs: approximately 9–10 minutes for the full PostgreSQL server suite under the measured load, and a few minutes for the database suite. Keep container-heavy opt-in tests separate using their existing environment flags. Compilation is additional to Go's reported package duration. The same 12-minute deadline is retained.

## Regression results

| Suite | Result |
| --- | --- |
| All 36 Go source-package paths, PostgreSQL unset | Passed; explicit paths avoid this checkout's protected `data/exec-home` traversal. Database-dependent tests skip in this run. |
| Full PostgreSQL server suite | Passed, 561.144s, 12-minute deadline. |
| Full PostgreSQL `agent`, `evidence`, `intercept` | Passed: 79.824s, 5.301s, 26.174s. |
| Full PostgreSQL `db` | Passed on the final idempotent migration, 150.492s, including all six previously failing upgrade fixtures. |
| Focused race suites: `db`, `agent`, `server`, `enrich`, `sandbox`, `traffic`, `evidence`, `chatgptplan` | Passed with disposable package databases. |
| Real Podman containment, detached-child timeout, exit-124 handling, scoped capture with PostgreSQL | Passed, 48.231s combined. |
| Real Podman scoped capture with PostgreSQL under `-race` | Passed, 15.896s on final migration. |
| Phase 16 complete mock-model / Podman / PostgreSQL task | Passed, 16.736s; one target operation. |
| Actual panel SIGKILL persisted-state recovery | Passed, 7.208s on final binary/migration; does not replace the six live checkpoints. |
| Node 22 frontend regressions | Passed: auth 40, OpenAI-compatible 10, scope approval 11, task egress 5, traffic stream 7, reducers 156. |
| Frontend TypeScript | `tsc --noEmit` passed. No browser interaction/visual QA performed for the new review page. |
| API-key providers | Existing Go/provider/frontend regressions passed; no API-key provider routing or selector options changed. |

During development, a new handler test incorrectly compared interfaces containing `http.HandlerFunc`; that test panicked and was corrected to check cached-access allocations and actual authentication responses. The initial full database run found six migration-replay fixture failures because migration 0035 recreated existing objects. The new, unpublished migration was made idempotent, including trigger recreation in the migration transaction; final tests use fresh disposable databases so checksum validation remains intact. No published migration was edited.

Local execution logs are in `/tmp/artex-phase17/` (not durable repository artifacts): `server-baseline.json`, `server-fixed2.json`, `go-all.log`, `postgres.log`, `db-final.log`, `race.log`, `podman.log`, `podman-race.log`, `e2e.log`, `panel-process-final.log`, `frontend.log`, and `tsc.log`. They may contain disposable setup tokens and are not included in the commit. The tests and the results above are the retained reproducible evidence.

## Reproduction entry points

Use disposable databases only. `ARTEX_PG_DSN` is suffixed by the relevant package TestMain, so each package gets its own database.

```sh
ARTEX_PG_DSN='<disposable URL>' go test ./server -count=1 -timeout=12m -json
ARTEX_PG_DSN='<disposable URL>' go test -p 1 ./db ./agent ./evidence ./intercept -count=1 -timeout=12m
ARTEX_PG_DSN='<disposable URL>' go test -race -p 1 ./db ./agent ./server ./enrich ./sandbox ./traffic ./evidence ./chatgptplan -run 'Test.*(ChatGPTPlan|PlanAction|PlanDispatch|PlanConcurrent|PlanRecovery|Phase16Restart|HandlerCached|Scoped|Capture|WorkerStops|Close|SandboxDispatch)' -count=1
```

For the actual executable test, build `go build -o /tmp/artex-phase17/artex-final ./cmd/artex`. Set `ARTEX_PHASE17_PANEL_BINARY` to that absolute path, `ARTEX_PHASE17_NETWORK` to the disposable internal Podman network, `ARTEX_PHASE17_CONTAINER_DSN` to PostgreSQL's address on that network, and `ARTEX_PHASE17_RUNNER_URL` to the real runner's internal URL. The runner must use the fixture token `phase17-synthetic-runner`; the cached panel runtime image is `docker.io/library/artex:local`. Run `go test ./server -run '^TestPhase17PanelProcessRecovery$' -v -count=1`. The test substitutes the package-suffixed database name into the container DSN and cleans up its own panel container. Supply the disposable PostgreSQL and runner separately; do not attach a production runner or database.

The existing Podman tests use `ARTEX_SANDBOX_DOCKER_TEST=1`, `ARTEX_SANDBOX_TEST_SOCKET`, and `ARTEX_SANDBOX_TEST_TARGET_IP`; the combined model task additionally uses `ARTEX_PHASE16_E2E=1`. The isolated target address in this run was `192.168.122.1`, not an Internet target. Preserve the existing Phase 15 worker/proxy image requirements.

## Remaining gate

The safe retry workflow, execution-specific capture identity, immutable complete lineage and verification gate, and all six live process-interruption checkpoints remain required. Do not clear holds manually to resume a guarded task, register this provider in the general selector, or claim production readiness from these tests. **Retain NO-GO.**
