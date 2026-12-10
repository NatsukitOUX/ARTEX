# Phase 17 continuation from df09b2cd

## Decision

**NO-GO. Phase 17 remains incomplete; the general task selector remains unchanged.**

This continuation adds durable runner admission, immutable task ownership, and an action-to-runner link. It validates actual runner process termination with a real Podman worker and a target-side counter. It does **not** complete the six live panel checkpoints, operator-authorized retry, or execution-specific HTTP provenance. The existing recovery holds, assessment workflow, and previous suite repairs are retained.

The completed Phase 16 regression below remains a **Phase 17 provenance failure**: its finding and goal proof are accepted with task-owned traffic but without a server-established execution-to-exchange link. Neither a runner receipt nor a human assessment closes that gap. Do not expose this provider or treat this iteration as readiness approval.

No live OpenAI inference or production target was requested. Inference used mock Responses and synthetic credentials; HTTP operations used the isolated synthetic target at `192.168.122.1`. Later regression invocations explicitly set `ARTEX_DNS_RESOLVERS=off`, and the two panel/combined fixtures now disable ambient DNS enrichment themselves. No Elisa target was used. No new shell/tool capability or provider fallback was enabled.

## Exact changed files in this continuation

- `agent/sandbox.go`
- `cmd/artex-runner/main.go`
- `db/chatgpt_plan_action_recovery.go`
- `db/chatgpt_plan_execution.go`
- `db/chatgpt_plan_execution_test.go`
- `db/chatgpt_plan_reconciliation.go`
- `db/chatgpt_plan_runs.go`
- `db/migrations/0036_chatgpt_plan_runner_admissions.sql`
- `deploy/helm/artex/templates/runner.yaml`
- `docker-compose.yml`
- `docker-compose.ghcr.yml`
- `docker-compose.sandbox.yml`
- `sandbox/client.go`
- `sandbox/docker.go`
- `sandbox/execution_http.go`
- `sandbox/execution_process_test.go`
- `sandbox/executions.go`
- `sandbox/executions_test.go`
- `sandbox/runner.go`
- `sandbox/types.go`
- `server/chatgpt_plan_execution.go`
- `server/chatgpt_plan_reconciliation.go`
- `server/chatgpt_plan_reconciliation_test.go`
- `server/engine.go`
- `server/phase16_podman_test.go`
- `server/phase17_panel_process_test.go`
- `server/server.go`
- `web/src/app/(main)/system/intercept/reconciliation/page.tsx`
- `PHASE17_VALIDATION.md`

## Durable runner state machine

The new authenticated runner endpoints are:

```text
POST /v1/tasks/{id}/executions                     reserve {action_key, request}
GET  /v1/tasks/{id}/executions/{execution}          inspect receipt
POST /v1/tasks/{id}/executions/{execution}/start    execute the identical request
POST /v1/tasks/{id}/executions/{execution}/cancel   fence an unstarted reservation
```

The runner generates the UUID. `(task_id, action_key)` is unique; repeated reservation with the same normalized request returns that identity, and a different request is rejected. The SQLite ledger uses WAL, `synchronous=FULL`, and conditional updates. Start must commit `reserved -> started` before entering the backend. Only that winner executes. A backend error, cancellation, process death, or completion-write failure leaves `started`: **outcome uncertain, replay prohibited**. A successful persisted backend return becomes `completed`, which means the command returned, not that every external side effect is known or successful.

Cancellation can atomically win `reserved -> not_executed`. That state proves this reservation did not enter the backend. It cannot cancel or relabel `started`/`completed`, and a cancelled ID cannot start. There is no transition back to `reserved`, no restart dispatcher, and no response replay that re-enters the backend. These guarantees concern one admission ID, not arbitrary future commands or exactly-once external execution.

The new API is separate from the unchanged legacy `/exec` API used by ordinary providers. Guarded `ExecInSandbox` uses the durable API after committing the original journal marker. Missing durable support fails closed; it never falls back to `/exec`. PostgreSQL commits the runner admission link before start, rechecking active consent, account/profile/model identity, access-token expiry, subscription scopes, current ARTEX session version, intent ownership, and recovery holds.

The runner ledger defaults to `/app/data/runner-state/executions.sqlite`, overridable by `ARTEX_RUNNER_EXECUTION_DB`. Compose adds a runner-only named volume, and Helm adds a separate runner-state subpath. Neither is mounted into worker containers. The ledger contains identifiers, states, timestamps and integrity digests, not argv, environment, stdout/stderr or OAuth credentials. It requires persistent storage with working SQLite locking/fsync semantics; network-filesystem and Kubernetes crash durability were not validated. Deleting the ledger is not reconciliation.

## Immutable identity and partial provenance

Migration 0036 adds:

- `chatgpt_plan_task_identity`: immutable task, consent UUID, original ARTEX actor, account/profile IDs, model, and consent timestamp. Binding creates it transactionally and existing bindings are backfilled. It has no credential foreign key: deleting an OAuth account must not erase the task's security classification or permit rebinding to another account. Task deletion still cascades, as with existing ARTEX audit data.
- `chatgpt_plan_runner_admissions`: immutable task/intent journal link to a unique runner UUID, normalized request digest, and the original consent/account/actor/profile/model snapshot. Contradictory identity, stale sessions, missing journals, recovery holds, revoked/deleted accounts, repeated admission and cross-task reuse are refused. Credentials are not copied.

`DockerBackend.Exec` now returns actual Docker/Podman exec and worker-container IDs, plus the proxy-container ID observed at backend dispatch. That proxy snapshot is not an exclusive capture lease and does not prove which proxy served a later exchange. A completed runner receipt persists these IDs and a SHA-256 digest of the backend response. `ExecRequestDigest` hashes normalized argv, environment, timeout, workdir and scope; `ExecResponseDigest` hashes output/exit metadata and backend IDs, excluding the admission UUID. These are **execution-message digests, not HTTP capture hashes**. A test recomputes the response digest and detects output mutation.

Authenticated operator review retrieves receipts using the server-persisted action link. Forged task/receipt relationships are not displayed. Review and assessment remain available to the original owner after account deletion. Human assessments remain separate from runner states. The UI explicitly says that command completion does not prove an external effect or authorize retry.

Still missing: an immutable exact model-tool-call/approval link, an execution-exclusive scoped proxy/capture identity, an exchange-to-execution link, and a finding/binding verifier for the entire chain. Workers/proxies can be reused and background traffic can outlive a foreground command. Assigning all task traffic to the latest receipt would be unsound. The actual dependency exposes `ToolContext.ToolUseID`, but the current dispatch context does not bind it and its matching approval audit into the journal; no guessed correlation was added.

**No positive retry workflow was added.** The runner can safely fence a reservation as not executed, but ARTEX still lacks a persisted exact tool continuation, a new linked attempt with fresh authorization/approval, and an auditable operator-to-attempt transition. The authenticated panel API cannot release a hold or start a retry. Unknown effects remain blocked; assessments cannot change this. The requested full-lineage rejection in `report_finding` / `prove_goal` also remains absent. These are explicit blocking failures, not completed features.

## Actual OS-process tests and execution traces

`TestExecutionRunnerProcessRecoveryPodman` launches the actual built `cmd/artex-runner`, uses rootless Podman and a synthetic HTTP target, sends SIGKILL, waits for the signalled process to exit, and starts a different process over the same ledger. The parent target survives runner death. Each case checks the durable state and rejects a repeated start.

| Runner checkpoint | Observed process recovery | Ledger state | Target operations |
| --- | --- | --- | --- |
| Reserved, before backend entry | PID 281406 -> SIGKILL -> PID 281427 | reserved, then cancellation fences not_executed | 0 |
| HTTP effect occurred, response deliberately withheld | PID 281435 -> SIGKILL -> PID 281615 | started / uncertain | 1 |
| Command returned and completion persisted | PID 281664 -> SIGKILL -> PID 281793 | completed | 1 |

Passed in 17.053s. These are runner lifecycle tests, **not the six live panel/model checkpoints**. The first case does not silently resume an approved action; it cancels its reservation before testing replay rejection.

The existing actual panel persisted-state regression also passed with the new implementation: PID **304359 -> SIGKILL exit 137 -> PID 304875**, pending/denied/allowed decisions and recovery holds preserved, 10.552s. It still uses seeded approvals, not a live model's approval waiter. Isolation self-test and real runner health were required.

### Six requested panel checkpoints

| Checkpoint | Current result |
| --- | --- |
| Before approval | Not exercised as a live model/panel process checkpoint. Pre-dispatch recovery holds remain tested. |
| Approval pending | Seeded pending decisions survive actual panel SIGKILL; live blocked tool continuation remains untested. |
| Approved, before execution | Seeded allowed decision survives panel restart. Runner reservation/cancellation survives runner SIGKILL separately; no combined live panel boundary. |
| HTTP side effect, before acknowledgement | Real runner SIGKILL: one effect, durable uncertainty, no replay. Panel interruption at this live boundary remains untested. |
| Traffic ingestion, before evidence binding | No live panel SIGKILL at this boundary. Scoped ingestion/idempotency and binding regressions run separately. |
| Finding and binding complete | Combined task passed, but that trace was not subjected to panel SIGKILL/restart. |

The normal executable still has no authenticated mock-task admission/control harness and does not reconstruct the lost tool continuation. No production provider registration or automatic replay was added to manufacture these checkpoints.

### Combined mock model / Podman / PostgreSQL trace

`TestPhase16ModelDrivenPodmanHTTP` now uses durable runner admission and checks that a completed admission cannot start again. Final run passed in **10.409s**:

```text
task=335 intent=1555 consent=stored task-bound UUID actor=ARTEX
runner_execution=635481e1-7ea8-4449-b92c-16d410f182cc
worker=e18b406af707c866bd5cbd1cf0274c1d37d43d42b70061fbbbe7d760c8584c25
proxy=bda131093d26cfa5009b56002bbbd7f3323b1678a0401c842b739a6706c86091
backend_execution=94a40de72865043ea8f9a61ceec9f96c3055f88fa6dd2ae920198f59536e7899
execution_request_sha256=e6059b7d90258c0a06ccb3ebfb9357ad4a2d9020a453f5182e4446efe545fd76
execution_response_sha256=18b1b6438d1fe7f2656e4a1f66a176a5a7a03ad4102c7db36275ab72a11a480a
approval=150 finding_node=1556 finding=218 binding=22
exchange=scoped-441cd5f94ecc794ee85b83f96ccc1825
http_request_body_sha256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
http_response_body_sha256=a09847824a946d083bfc0d02ef86657db159dbaa61ab23f809790dcc69119fd9
operations=0 pending -> 1 completed -> 1 after replay and negative probes
```

The fixture checks the saved consent UUID against its actual run; it is not reconstructed from the IDs printed here. Cross-task evidence binding is rejected. Worker credential isolation and out-of-scope egress remain tested. The trace's identifiers are genuine but **the exchange-to-execution edge is absent**, so the goal proof accepted in this run does not satisfy Phase 17.

## Current regression results

| Check | Result |
| --- | --- |
| All 36 Go source-package paths, PostgreSQL unset | Passed; database-dependent tests skip in this run. Traffic 92.911s; server 61.408s. |
| Full PostgreSQL db / agent / evidence / intercept | Passed: 193.288s / 99.997s / 10.665s / 41.699s. Migration upgrade/replay coverage retained. |
| Focused race suites: db, agent, server, enrich, sandbox, traffic, evidence, chatgptplan | All eight passed: 32.094s / 14.479s / 28.430s / 1.615s / 2.443s / 5.126s / 5.824s / 1.060s. |
| Final focused new admission, receipt, and integrity checks | Passed under `-race`: db 15.611s, server 8.454s, sandbox 1.762s. |
| Real Podman containment, detached-child termination, exit-124, scoped capture + PostgreSQL | Passed, 56.043s. |
| Actual runner process recovery | Passed, 17.053s; three runner boundaries, not six panel checkpoints. |
| Actual panel persisted-state recovery | Passed, 10.552s; seeded state limitation above. |
| Combined mock-model / Podman / PostgreSQL task | Phase 16 regression passed, 10.409s; still fails the stronger Phase 17 provenance requirement. |
| Frontend, cached Node 22 container with network disabled | Auth 40, provider compatibility 10, scope approval 11, task egress 5, traffic stream 7, reducers 156 passed; TypeScript `tsc --noEmit` passed. No browser interaction/visual QA performed. |
| API-key provider compatibility | All-package and frontend regressions passed; no API-key provider routing or selector change. |
| Compose configuration | All three files parsed; runner-state volume is mounted only by runner. |
| Helm | Rendering test skipped because `helm` is unavailable. Runtime Kubernetes durability is unvalidated. |
| Full PostgreSQL server, original 12-minute deadline | Single clean run timed out at 720.100s after 798 top-level passes. All 88 unfinished tests passed separately in 26.182s. Across those runs: 886 distinct passed, 43 skipped. The single-run deadline remains failed. |
| Whitespace/error check | `git diff --check` passed. |

New security and failure checks include 24 concurrent starts through two ledger connections (one backend entry), 24 cancel/start races, persistence failure before backend entry (zero entries), and completion-write failure (one entry, durable uncertainty, no replay). Changed commands/scopes, cross-task execution references and forged runner authentication are rejected. The database/API checks cover missing journal, revoked consent, expired access credentials, stale ARTEX session, changed/contradictory ownership, immutable-record mutation, forged assessment fields, repeated assessments and original-owner review after account deletion. Existing mock quota/interruption/incomplete-stream/no-fallback and scoped capture/evidence-negative suites passed; these cases were not all combined with panel OS termination.

### Server-suite timing investigation

The first current full server run ran alongside broad Go compilation/tests and the PostgreSQL package suites. It hit 720.201s at `TestTrafficIngestRequiresAuth`, whose running time was 0 seconds. No assertion failed before the deadline. The active stack was reading a PostgreSQL result during `InitSecrets`, not an established stuck test. The 512 MiB upload fixture took 33.29s, versus 13.24s in the prior measured run. Its timeout dump contained 68 goroutines and **zero enrichment worker stacks**; the former 1,324-worker leak did not recur. Some recording-proxy listener goroutines remained, so this is not a claim that every lifecycle leak is eliminated.

A first standalone rerun reused the timed-out database and visibly restored leftover task fixtures. It was intentionally interrupted and excluded from pass results. The final rerun uses a fresh database prefix and no concurrent broad tests. The clean run also timed out at 720.100s after 798 top-level passes, while `TestCustomToolExecMasking` had run for four seconds. Its active stack was in `KillLocalTaskProcesses`' 40ms polling path, reached from `Engine.Pause` during `restoreTaskRuntimes`/fixture startup. There were 73 goroutines. The clean upload boundary test took 10.53s, so competing broad workloads explain part of the first slowdown but cannot explain the entire remaining suite overrun.

The fixture database accumulated 11 ordinary created/paused task rows (no Plan identity); repeatedly constructing servers on that state, including with cancelled startup contexts, invokes fail-closed recovery and local-process scans. This is measured cumulative fixture work, not evidence that the final test itself deadlocked. The existing enrichment shutdown and handler caching fixes remain present. No production recovery checks or process cleanup were weakened to shorten tests.

All registered server test names were enumerated; subtracting completed pass/skip names left 88 tests. They all passed on a fresh package database in 26.182s. Together the two runs cover 886 distinct passing tests and 43 existing opt-in/platform skips. This preserves functional coverage but does **not** make the 12-minute monolithic suite pass. Its timing remains a validation limitation on this host; the earlier 9m21s observation is not a reliable current upper bound. No timeout was increased and no test was removed or skipped to obtain a pass.

## Reproduction

Use disposable PostgreSQL only. The named disposable PostgreSQL/runner containers and Phase 17 test networks were removed after validation. Logs for this continuation are under `/tmp/artex-phase17-cont/`; logs may contain synthetic setup tokens and are not committed. The source tests and summaries here are retained evidence.

```sh
go build -o /tmp/artex-phase17-cont/artex-runner ./cmd/artex-runner
ARTEX_PHASE17_RUNNER_BINARY=/tmp/artex-phase17-cont/artex-runner \
 ARTEX_SANDBOX_DOCKER_TEST=1 ARTEX_SANDBOX_TEST_SOCKET='<rootless socket>' \
 ARTEX_SANDBOX_TEST_TARGET_IP='<isolated synthetic target IP>' \
 go test ./sandbox -run '^TestExecutionRunnerProcessRecoveryPodman$' -v -count=1 -timeout=3m

ARTEX_DNS_RESOLVERS=off ARTEX_PG_DSN='<disposable URL>' \
 go test ./server -count=1 -timeout=12m -json
```

Run the full server suite without concurrent broad compilation, race or database suites for meaningful duration comparison. The combined task uses `ARTEX_PHASE16_E2E=1` plus the same Podman/target flags. Build `cmd/artex` for the panel test and set `ARTEX_PHASE17_PANEL_BINARY`, `ARTEX_PHASE17_NETWORK`, `ARTEX_PHASE17_CONTAINER_DSN`, and `ARTEX_PHASE17_RUNNER_URL`; use a disposable internal network, PostgreSQL and a real runner with the fixture token `phase17-synthetic-runner`. See `server/phase17_panel_process_test.go` for the full setup contract. The runner-process fixture uses the cached Phase 15 proxy and worker images; no image pull or live inference is needed.

## Required before changing the no-go decision

1. Bind the exact tool call and approval to each action without ambiguity.
2. Isolate capture attribution per execution, including background/concurrent processes; persist and verify every provenance edge before accepting a verified finding.
3. Implement an authenticated, transactional operator retry attempt with fresh authorization and applicable approval, preserving all prior attempts.
4. Exercise all six boundaries in the actual panel/runner task path with independent mock/target processes and target counters.

The following section is historical evidence for **df09b2cd**, not a claim that its missing-runner statements describe this continuation. Current results above supersede it.

---
