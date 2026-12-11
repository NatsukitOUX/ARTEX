# Phase 18A: shipped application readiness

Continuation from `2f2987ae` on `feature/chatgpt-plan-provider`.

## Decision

**GO for the Phase 18A scope.** The guarded ChatGPT Plan workflow now runs in
the shipped `cmd/artex` executable, with the embedded production frontend,
against a mock Responses endpoint. The six restart checkpoints, the seven
further restart scenarios and the six operator-retry scenarios of Phase 17E/17F
pass against that executable, the operator page was exercised in a browser
against it, and four recovery limitations were closed or bounded.

**NO-GO, unchanged, for exposing the ChatGPT Plan provider in the task
selector.** Nothing in this phase adds the provider to a selector, a provider
list or a routing file. The shipped-application requirement is met for mock
inference only; the live-model readiness requirements have not been attempted
and are listed under *Remaining blockers*.

No live OpenAI inference, production service or non-synthetic target was used.
Model traffic came from the mock Responses server of the test process. Targets
were the counting listener on the isolated address `192.168.122.1` and
documentation addresses. Migrations 0037–0040 are byte-identical; 0041 and
0042 are new.

## 1. The retry refusal path

`dispatchRetryAttempt` (`server/chatgpt_plan_execution.go`) built its refusal
as a closure that called `call.Block(...)`, while the validation above it
handled `call == nil`.

**Finding.** It could not panic: `(*agent.ContinuationCall).Block` is safe on
a nil receiver (`agent/continuation.go`). But the path was reachable and did
the wrong thing quietly. A guarded task's run context has no continuation call
whenever the tool runs outside the journal wrapper or the process does not own
the task (for one: its ownerships were released at shutdown while a worker
step was starting). In that case:

- the refusal was returned to the caller but **not recorded**, and the task
  was **not held**;
- `BeforeExec` in `Engine.withTaskSandbox` (`server/engine.go`) had already
  written the retry intent's action-journal row through the call-less
  `MarkChatGPTPlanSandboxDispatch`, before the retry check ran.

**Change.** Every guarded sandbox dispatch without a journaled tool call is
now refused before the journal and the runner, and the task is held:

- `Engine.withTaskSandbox`: with no continuation call, a guarded task goes to
  `refuseUnjournaledPlanDispatch` before any journal row is written. An
  unguarded task is unaffected.
- `dispatchGuardedSandbox`: takes the call once, refuses and holds if it is
  nil, and passes it on explicitly.
- `dispatchRetryAttempt`: explicit `call == nil || attempt == nil` guard; the
  identity check additionally requires the call's intent and the run's intent
  to be the attempt's retry intent.
- `Engine.planBlock` (set to `Server.blockGuardedPlanTask`) records the
  recovery block and pauses the task.

**Tests** (`server/phase18a_dispatch_test.go`,
`TestPlanDispatchWithoutAJournaledCallFailsClosed`): retry intent, original
intent, planner and unknown intent with no call; a typed-nil call; direct
`dispatchGuardedSandbox` and `dispatchRetryAttempt` with a nil call and a nil
attempt; calls with a mismatched tool-use id, intent or digest; a valid but
unapproved call; nil-receiver methods. Each asserts the error kind, the
recorded hold and recovery block, the paused task, zero runner reserve/start
calls, and unchanged admission and journal rows.

## 2. The operator interface

### Build

`npm run build:static` (Next.js production static export, the build the
Dockerfile and `build.sh` use), copied to `server/webui/dist`, compiled into
the binary with `go build -tags embedui ./cmd/artex`. The browser talked to
that one process; there was no dev server and no proxy.

### Browser run

Chrome, driven through the DevTools protocol in an isolated context, against
the panel that `TestPhase18ABrowserFixture`
(`server/phase18a_browser_fixture_test.go`) holds open: the shipped binary in
validation mode, the real runner, rootless Podman and PostgreSQL, with a task
of the signed-in account stopped over an action of uncertain outcome (runner
receipt `started`, one request counted at the target), a guarded task of
another account, and an ordinary task. Page:
`/system/intercept/reconciliation/`.

| Area | What was done | Observed |
| --- | --- | --- |
| Authentication | Opened the page with no session | Redirected to `/login`; nothing stored in the browser |
| | Called the recovery, resume, consent and validation routes with no session | 401 each |
| | Signed in with a wrong password | "Incorrect username or password"; still on `/login` |
| | Signed in | Page available |
| Disabled states | Empty and non-numeric task id (`1; drop`) | *Load task* disabled |
| Task ownership | Loaded the other account's guarded task, and the ordinary task | "Forbidden" for both; no record of either shown |
| Evidence and receipts | Loaded the held task | Paused, held, owner; consent state and expiry; the uncertain call with its recorded reason, classification, runner receipt `started (execution …)`, capture evidence (session not recorded, 0 exchanges), arguments; resume blocked with the server's reason |
| Disabled states | Retry form: justification only; plus acknowledgement; consent without acknowledgement | *Authorize retry* disabled in each |
| | Resume while blocked | Justification field and button disabled |
| | Forced the disabled *Resume* button enabled in the DOM and clicked it | No request was sent |
| Server decides | With the session token, outside the page: resume; retry without acknowledgement; without consent; with a forged digest; with no digest; naming another call; with extra identity fields; consent renewal without consent | 409 blocked; 409 refused; 409 refused; 409 blocked; 409 blocked; 409 blocked; 400; 400. No attempt created; task still held and paused |
| Consent expiry | Expired the consent in the database, reloaded | "Consent has expired"; the retry form is gone ("Retry blocked: consent…"); resume blocked with both reasons; renewal form shown, *Renew consent* disabled until justification and the checkbox |
| Consent renewal | Renewed through the page | Page refreshed: consent current with the new expiry, "Consent renewals (1)", retry form back; task still paused and held |
| Stale digest | Filled the retry form; recorded an operator assessment through the API (as another tab would); clicked *Authorize retry* | 409; the page shows the server's words ("the action's outcome or evidence is not what was reviewed; load the recovery view again before deciding"), shows the refreshed records including the new assessment, and has cleared both acknowledgements; the button is disabled again; no attempt created |
| Retry acknowledgement | Acknowledged and consented again, authorized | Attempt 1 shown with its new intent, "not yet admitted"; original marked "superseded … never runs again"; re-issued call "received / never started"; task still paused and held; nothing ran |
| Resume decision | Entered a justification, clicked *Resume guarded task* | Accepted; page refreshed to not paused, not held; resume disabled ("the task is not stopped in this panel process") |
| | | The re-issued call raised a **new** pending approval and did not run until it was allowed |
| Refresh after decisions | Reloaded after the task finished | Original still `uncertain`, superseded; attempt 1 with its own execution id; decisions listed |
| API errors | Stopped the panel, clicked *Load task* | "Failed to fetch"; the task and every decision control removed from the page |

Final state of that task as the harness recorded it: task done, goal met, two
target operations (the uncertain original and the one approved retry), two
admissions with different execution ids, approvals `#2 allowed, #4 allowed`,
one finding, one binding, lineage complete.

### Defect found and fixed

The first browser run showed that **a refused decision was invisible**. After
any decision the page reloaded the task by clearing it first, which unmounted
the card holding the error. A stale-digest retry was correctly refused by the
server and created nothing, but the operator saw only a blank form.

Fixed in `web/src/app/(main)/system/intercept/reconciliation/page.tsx`: a
refresh after a decision keeps the task on screen while its records are read
again, so the refusal stays next to the call it concerned; a refused retry
clears the acknowledgement and consent checkboxes, so the operator has to
review the refreshed records and decide again; if the records cannot be read,
the task is removed rather than left stale. `errorText`
(`web/src/lib/plan-recovery.ts`) shows the panel's `detail` for 409 answers
instead of "HTTP 409". The table above is the second run, on the fixed build.

### The interface cannot authorize against the server

- The page never constructs a decision the panel did not offer: `callKind`,
  `retryRequest`, `resumeRequest`, `consentKind` and `consentRequest`
  (`web/src/lib/plan-recovery.ts`) return nothing for an unrecognised or
  missing state, a missing digest or an incomplete form
  (`web/src/lib/plan-recovery.test.mjs`, 5 tests).
- Bypassing the page changes nothing, as the *Server decides* row shows: every
  rule is enforced by the panel on the authenticated session, and identity
  fields in a request body are rejected outright.

Not covered by the browser run: the approvals page (the re-issued call was
approved through the same API that page uses), other browsers, and
accessibility beyond the roles the page already declares.

## 3. The shipped application

### Plan validation mode

There was no way to run the guarded workflow in `cmd/artex`: no route creates
a guarded task and nothing binds the Plan provider. Phase 17E/17F therefore
re-executed the test binary as the panel. `server/chatgpt_plan_validation.go`
adds **plan validation mode** to the shipped binary:

| Property | How it is enforced |
| --- | --- |
| Off by default | `PlanValidationFromEnv` returns nil unless `ARTEX_PLAN_VALIDATION=synthetic-fixtures-only`. With the mode off the validation routes are not registered (`registerPlanValidationRoutes`) |
| Start-time only | Read once from the environment in `cmd/artex/main.go`. No request, setting, database row or UI control turns it on or changes it |
| Half-configured stops the start | A mock URL or faultpoint without the acknowledgement, another acknowledgement value, a missing mock URL, an unknown faultpoint, or a sandbox mode other than `required`: the process exits |
| Loopback mock only | `ARTEX_PLAN_VALIDATION_MOCK_URL` must be exactly `http://127.0.0.1:<port>/v1/responses` (`chatgptplan.CheckLoopbackMockURL`), checked at start and again by `chatgptplan.NewCompatibilityProvider`, which accepts nothing else. There is no general endpoint override |
| No OpenAI | The process's Plan OAuth client is pointed at the reserved issuer `https://plan-validation.invalid`: a real ChatGPT credential is refused, the synthetic one can never be refreshed, Plan OAuth login does not work in this mode |
| Fixture tools only | A validation task's tools are replaced by `planValidationTools`: ARTEX's own `add_intent`, `prove_goal`, `traffic_search`, `report_finding` under `fixture_*` names, plus `fixture_http_get`, one `curl` GET inside the task sandbox. The provider admits only `fixture_*` names |
| Synthetic targets only | The create route and `fixture_http_get` accept only a literal private, link-local, loopback or documentation address (`planValidationAddress`), plain `http`, no credentials; the task's scope, the target gate, the egress proxy and the human approval rule apply on top |
| Authenticated, consented | `POST /api/chatgpt-plan/validation/tasks` and `.../{id}/start` need a login session; create needs explicit consent; start needs the task's owner |
| Selector untouched | No selector, provider registry or task-router file changed. A startup warning names the mode on every start |
| Guarded tasks never fall back | In every mode, the agent resolver gives a guarded task its guarded agents or none (`planAgentsFor` in `server/server.go`): the ordinary provider chain is never a fallback |

`ARTEX_PLAN_VALIDATION_FAULTPOINT=<name>|<detail>` blocks the process at a
named checkpoint after writing a marker file, so the harness can kill it
exactly there; `observe` writes markers without blocking. `faultpoint` hooks
are no-ops unless a handler is installed, and only this mode installs one.

Unit tests: `server/phase18a_validation_mode_test.go` (environment parsing
with 20 refused configurations including 15 non-loopback or malformed mock
URLs; target validation; mode off: routes absent, a guarded task resolves no
agents and is not runnable, an ordinary task is not treated as guarded).

### Harness

`server/phase18a_shipped_test.go`. With `ARTEX_PHASE18_PANEL_BINARY` set, the
Phase 17E/17F scenarios start that executable instead of the re-executed test
binary: `artex -addr 127.0.0.1:<free> -data <root> -proxy 127.0.0.1:0
-exec-uid -1`, first-run account creation through `/api/auth/init` with the
setup token from the panel's own log, login through `/api/auth/login`, task
creation and start through the validation routes, restart recovery through the
operator API, approvals and scope changes through the ordinary routes.

Result with the embedded-UI binary: see *Regression results*,
`harness_shipped`.

### Two defects the shipped path exposed

1. **An automatic decision could be taken for the human approval.**
   `db.ChatGPTPlanCallApproval` adopts the approval request of a suspended
   call after a restart. In the shipped path the fixture's arguments carry the
   target URL, so the target gate writes its own already-decided record
   ("covered by an operator-approved egress grant", `decided_by = system`) for
   the same call, with the same tool-use id and digest. The lookup matched
   that record, treated the call as approved, and the GET ran with no human
   decision. The test-binary fixture never showed this because its tool took
   no arguments. Fixed: the lookup now takes only a pending request or one a
   human decided (never `system`, `rule` or `model`). Regression case in
   `db/chatgpt_plan_continuation_test.go`
   (`TestPlanCallApprovalBelongsToTheSuspendedCall`).
2. The validation tool resolver was installed before the ordinary one and was
   overwritten by it; the planner then offered the full tool set, which the
   provider refuses. `initPlanValidation` now runs after `wireTools`.

### Differences between the shipped binary and the re-executed test binary

| | Re-executed test binary (17E/17F) | Shipped `cmd/artex` (18A) |
| --- | --- | --- |
| Start-up | Test code builds Manager, Server and Engine | `main()`: flags, environment, config, key files, migrations, listeners |
| Frontend | None | Embedded production build |
| Account | Password version set in code, token signed in the test | First-run setup token, `/api/auth/init`, `/api/auth/login` |
| Task setup | Direct database calls in the child | `POST /api/chatgpt-plan/validation/tasks` |
| Provider binding | Once, at child start | At the validation start route, and again at each operator resume decision (the operator's authenticated request is what binds it) |
| "Provider refused" evidence | Error from binding at start | Derived from the refused resume |
| Resume after restart | Control file read by the child | `POST /api/chatgpt-plan/tasks/{id}/recovery/resume` |
| Agent resolver | Replaced wholesale by the child | The production resolver, with guarded tasks routed to their guarded agents |
| HTTP fixture | Fixed `curl` to a configured URL | `fixture_http_get {"url"}`, validated, then `curl` in the sandbox; the target gate therefore also records its decision |
| Checkpoints | Handler installed by test code | `ARTEX_PLAN_VALIDATION_FAULTPOINT` |
| Graceful stop | Control file | `SIGTERM` |
| Recovery view owner before the first decision | `this_process` | `none` until the resume decision binds the provider |

What the shipped run still does not match in a deployment:

- **Privilege drop.** The panel ran as a plain user with
  `ARTEX_ALLOW_UNISOLATED=1 -exec-uid -1`; the UI shows the "agent isolation
  is degraded" banner. Guarded tool calls run in the runner's containers, not
  on the host, but host-side isolation of a root-started panel was not
  exercised here.
- **Container image.** The binary was built locally, not taken from the
  release image; `start.sh`, the image's tool set and its user were not used.
  The panel-in-a-container SIGKILL test (`panel_sigkill`) still uses the
  earlier path.
- **Harness assistance.** The harness creates the task's data directories with
  open permissions (the runner's containers write there as another uid),
  reads PostgreSQL and marker files directly to assert state, and expires or
  revokes consent with SQL.
- **TLS and reverse proxy.** Plain HTTP on loopback.

## 4. Recovery limitations

### Renewal of expired task consent — implemented

Consent lasts one hour and belongs to the login session that gave it. A task
held for recovery can outlive both, and until now nothing could continue it.

- Migration `0041_chatgpt_plan_consent_renewals.sql`: an append-only record
  (no update; no delete while the task exists).
- `db.RenewChatGPTPlanTaskConsent` (`db/chatgpt_plan_consent.go`): in one
  transaction, for the task's owner, with explicit consent and a justification,
  moves **only** the authorization's expiry (one hour, never more than 24) and
  login-session version, and records the renewal. Run id, task binding, actor,
  account, profile, model, scope and `consented_at` are not written. It
  refuses a revoked authorization, another actor, an authorization that no
  longer matches the immutable task identity, and a credential or profile
  that would fail the ordinary consent check. It neither claims nor releases
  the task.
- `POST /api/chatgpt-plan/tasks/{id}/recovery/consent`
  (`chatgptPlanRenewConsent`): authenticated owner only; changes nothing else.
  The task continues only through a separate resume decision.
- Recovery view: `consent` (`current`, `expired`, `other_session`, `revoked`),
  `consent_renewable`, `consent_renewals`. Operator page: consent panel and
  renewal form.

A renewal by a new login session (after a password change) is accepted: it is
a fresh consent by the same authenticated subject, and the old session's
token is refused everywhere as before. Revocation stays final.

Validated: `db/chatgpt_plan_consent_test.go`
(`TestPlanConsentRenewalKeepsIdentityAndOwnership`: identity columns and the
owner's live claim unchanged; refused cases; append-only record),
`server/phase18a_consent_test.go` (authentication, ownership, body
validation, expiry, new session, revocation, another owner's task untouched),
`server/phase18a_consent_restart_test.go`
(`TestPhase18AConsentRenewalAfterRestart`, real processes, both panels: an
approved and admitted action, panel killed, consent expired, the new panel
refuses provider and resume, renewal leaves hold, receipt `reserved`, journal,
admission and identity unchanged, then resume completes with the **same**
execution id), and the browser run.

### Provider failures after restart — validated, no code change needed

`provider_interrupted_after_restart` (17E) already showed that when every
model request of the restarted panel is cut, the conversation stops and
nothing is repeated. `TestPhase18AProviderRestoredAfterRestart`
(`server/phase18a_provider_test.go`) adds the other half: the endpoint comes
back. The task then finishes through the planner's ordinary rounds on the
work already recorded: one target operation, one approval, one dispatch, one
admission, one finding, one binding, lineage complete, goal met.

Limits: this is the mock's deterministic script. The worker intent whose
conversation was cut stays `blocked`; anything a live model chose to do next
would be a new intent with its own approval, which is safe but not the same
as continuing the interrupted conversation. Rate limits, partial streams and
authentication failures of a live endpoint are untested.

### Takeover when the previous owner process has died — validated, bounded

Ownership of a guarded task is a PostgreSQL session-level advisory lock held
on a dedicated connection (`db.ClaimChatGPTPlanTask`). When the owner process
dies, its connection closes and PostgreSQL releases the lock; the next panel
claims the task with the owner's current consent. Every SIGKILL scenario is
such a takeover, on both panels, and `second_panel_and_competing_claim` shows
a second panel is refused while the owner lives.

There is deliberately **no forced takeover**. If the owner's host vanishes
without closing its TCP connection, the lock is held until PostgreSQL notices
(TCP keepalive / `tcp_user_timeout` of the deployment). An API to break the
lock earlier would let two processes run one task, so none was added; the
bound is a deployment setting and is listed under *Deployment limitations*.

### The immutable action journal — hardened

The journal (`chatgpt_plan_sandbox_dispatches`) was append-only by
convention. No code updated or deleted a row, but deleting the intent node of
a dispatched action (a graph edit, `ExplorationStore.CancelIntent`) removed
the row, and with it the runner admission and execution lineage, through the
foreign-key cascade.

Migration `0042_chatgpt_plan_action_journal_guard.sql`: the database refuses
any update, and any delete while the task exists and is not archived. The row
goes only with its task. `db/chatgpt_plan_journal_guard_test.go`
(`TestPlanActionJournalIsKeptWhileItsTaskExists`): direct update, direct
delete, deleting the intent node, and the graph edit are refused and leave
the row unchanged; a second call-less dispatch of the same intent is refused;
deleting the task removes the row.

Nothing in this phase writes to the journal in a new way. Item 1 removed one
write (the journal row of a refused, call-less dispatch).

### Subagent continuation and unsupported tools — investigated, fail closed

- There is no sub-agent tool in the `agent` package; a guarded task has
  planner and worker conversations only.
- The continuation journal wraps the tools of the planner round
  (`captureRun`) and the worker. The goal-decomposition session
  (`agent/goals.go`) and tools the SDK adds itself (`ExecuteExtraTool`,
  `WebSearch`) are **not** journaled. For a guarded task none of them can
  reach the sandbox: the provider refuses any request that lists a tool that
  is not `fixture_*` (plus the small local graph set), and since item 1 a
  sandbox dispatch without a journaled call is refused and holds the task.
- A deferred tool reached through `ExecuteExtraTool` would arrive with a tool
  name that does not match the stored call and is blocked.
- Under the required sandbox, workers have background tasks disabled.

So unsupported tools are refused, not continued. Making them continuable is
not done and is listed below.

## 5. Regression results

One sequence on the final tree, each suite on a fresh database of the
disposable PostgreSQL container, rootless Podman 5.4.2, Node 22.23.3.

| Suite | Command (abridged) | Result |
| --- | --- | --- |
| Frontend type check | `tsc --noEmit` | pass |
| Frontend lint | `biome lint` | pass (no errors) |
| Frontend unit tests | all 21 `test:*` scripts, including `test:plan-recovery` (5 tests) | pass |
| Frontend production build | `npm run build:static`, embedded with `-tags embedui` | pass |
| Go build and vet | `cmd/artex` (plain and `embedui`), `cmd/artex-runner`, `go vet` of every package | pass |
| gofmt | all Go files | every file of this phase clean; one file not touched by this phase, `sandbox/scoped_capture_podman_test.go`, was already unformatted at `2f2987ae` and is left as it is |
| Server | `go test ./server` (PostgreSQL) | pass, 317 s |
| Database | `go test ./db` (PostgreSQL) | pass, 328 s |
| Other PostgreSQL packages | `./agent ./intercept ./guard ./evidence ./traffic` | pass |
| All other packages | every package except `./server`, no database (includes `./chatgptplan` provider compatibility) | pass |
| Race | `./intercept ./sandbox ./traffic ./evidence ./chatgptplan ./faultpoint` | pass |
| Race | `./db -run 'Plan|Lineage|Retest|Continuation'` | pass |
| Race | `./agent -run 'Continuation|Plan|Capture|Reissued'` | pass |
| Race | `./server -run 'Plan|Guarded|Queue|Resume|Verif' -count=3` | pass |
| Sandbox, Podman | `go test ./sandbox -v` with the runner binary and proxy image | 150 pass, 0 fail, 2 skipped (`TestKubeChartPolicy`, `TestKubeSandboxE2E`: no Kubernetes) |
| Model-driven, Podman | `TestPhase16ModelDrivenPodmanHTTP`, `TestPhase17DModelDrivenLineagePodman` | pass |
| Restart harness, re-executed test binary | 13 restart + 6 retry scenarios, consent renewal, provider restored | 23 pass, 0 fail, 337 s |
| **Restart harness, shipped binary with embedded UI** | the same, `ARTEX_PHASE18_PANEL_BINARY` | **23 pass, 0 fail, 354 s** |
| Panel container SIGKILL | `TestPhase17PanelProcessRecovery` | pass |
| Browser | section 2 | manual run through the DevTools protocol; not an automated suite |

Not run: Kubernetes sandbox tests (no cluster), `-race` on the restart
harness (it starts separate processes), any live-model test.

Reproduction of the shipped-binary harness:

```
cd web && npm run build:static && cd .. && rsync -a --delete web/out/ server/webui/dist/
go build -tags embedui -o /tmp/artex-ui ./cmd/artex && go build -o /tmp/artex-runner ./cmd/artex-runner
ARTEX_PG_DSN=... ARTEX_DNS_RESOLVERS=off ARTEX_PHASE16_E2E=1 ARTEX_PHASE17E=1 \
ARTEX_SANDBOX_DOCKER_TEST=1 ARTEX_SANDBOX_TEST_SOCKET=/run/user/1000/podman/podman.sock \
ARTEX_SANDBOX_TEST_TARGET_IP=<isolated address> ARTEX_PHASE17_RUNNER_BINARY=/tmp/artex-runner \
ARTEX_PHASE18_PANEL_BINARY=/tmp/artex-ui \
go test ./server -run 'TestPhase17ERestartCheckpoints|TestPhase17FOperatorRetry|TestPhase18A' -v
```

Add `ARTEX_PHASE18_BROWSER=<file>` and run `TestPhase18ABrowserFixture` to
hold a panel open for a browser; create `<file>.done` to end it.

## Source paths

New:

- `server/chatgpt_plan_validation.go` — plan validation mode.
- `db/chatgpt_plan_consent.go`, `db/migrations/0041_chatgpt_plan_consent_renewals.sql` — consent renewal.
- `db/migrations/0042_chatgpt_plan_action_journal_guard.sql` — journal guard.
- `CHATGPT_PLAN_PROGRESS.md` — progress and remaining work across all phases.
- Tests: `server/phase18a_dispatch_test.go`, `server/phase18a_validation_mode_test.go`,
  `server/phase18a_consent_test.go`, `server/phase18a_consent_restart_test.go`,
  `server/phase18a_provider_test.go`, `server/phase18a_shipped_test.go`,
  `server/phase18a_browser_fixture_test.go`, `db/chatgpt_plan_consent_test.go`,
  `db/chatgpt_plan_journal_guard_test.go`.

Changed:

- `server/chatgpt_plan_execution.go`, `server/engine.go`, `agent/continuation.go` — item 1.
- `server/server.go` — `planBlock`, validation init, guarded-task agent resolution, readiness.
- `server/chatgpt_plan.go`, `server/chatgpt_plan_operator.go` — validation and consent routes, consent in the recovery view, provider binding at the resume decision in validation mode.
- `cmd/artex/main.go` — reads the validation environment.
- `chatgptplan/compat_provider.go` — `CheckLoopbackMockURL` extracted; behaviour unchanged.
- `faultpoint/faultpoint.go` — `Install`, `Known`.
- `db/chatgpt_plan_continuation.go` (+ test) — approval lookup ignores automatic decisions.
- `server/phase17e_restart_test.go`, `server/phase17f_retry_test.go` — shipped-binary mode; the mock issues `fixture_http_get` with a URL.
- `web/src/lib/plan-recovery.ts` (+ test), `web/src/app/(main)/system/intercept/reconciliation/page.tsx` — consent, refusal display.

## Deployment limitations

- Plan validation mode is a test facility. A process started with it must not
  be used for real work: Plan OAuth is disabled in it and it prints a warning
  at every start. It must not be set in a production environment file.
- Dead-owner takeover waits for PostgreSQL to drop the dead owner's session.
  Set server-side TCP keepalives (or `tcp_user_timeout`) so that a vanished
  host is noticed in bounded time; a connection pooler in transaction mode
  between the panel and PostgreSQL would break session-level locks and is not
  supported for this.
- Migration 0042 makes the database refuse to delete a dispatched guarded
  intent while its task exists. A graph edit that would do so now fails with
  that error; delete or archive the task instead.
- A renewed consent of a new login session does not reach a provider already
  bound in a running process; that process keeps refusing until an operator
  resume binds it again (validation mode) or the panel restarts.
- The shipped run did not exercise privilege drop, the release container
  image, TLS or a reverse proxy (see section 3).

## Remaining blockers for selector exposure

1. **No live-model run.** Every model response in Phases 16–18A came from a
   mock. The provider (`chatgptplan.CompatibilityProvider`) is a loopback-only
   prototype that accepts only `http://127.0.0.1` and `fixture_*` tools; a
   production provider, its request shape against the real endpoint, streaming,
   rate-limit and error handling do not exist.
2. **No production entry point.** Guarded tasks are created only by the
   validation route. A real consent flow, credential binding for a real
   account, and scope selection for real targets are not designed.
3. **Authorization scope.** `synthetic_local_fixture` is the only scope the
   database accepts.
4. **Tool coverage.** Only the fixture tools are journaled and continuable.
   ARTEX's ordinary tools (shell, browser, MCP, skills, web fetch, deferred
   tools, goal decomposition) have no continuation or replay classification.
5. **Live failure modes after restart**: partial streams, rate limits, token
   refresh during recovery.
6. **Deployment path**: root-started panel with privilege drop, release
   image, TLS, multi-panel deployments behind a pooler.
7. **Operator interface**: validated in one browser on one page; the
   approvals page and accessibility were not part of this run.

---

# Phase 18B: operator list of guarded tasks

Continuation from `a0845d4b`. Scope: recovery no longer depends on knowing a
task id. The selector decision is unchanged: **NO-GO**.

## What changed

- `db.ChatGPTPlanOperatorTasks` (`db/chatgpt_plan_consent.go`): the guarded
  tasks of one owner with, for each, hold, consent state for the current
  login session, uncertain calls without a retry attempt, suspended calls,
  pending approvals and recovery blocks. Tasks that wait for a decision come
  first. Soft-deleted tasks and tasks of other accounts are not returned.
- `GET /api/chatgpt-plan/recovery/tasks` (`chatgptPlanOperatorTasks`):
  authenticated; lists the caller's own tasks; reads only.
- Operator page: "Your guarded tasks" with a *Review task N* button per task
  and a refresh button; the list is read again after every load and decision.
  A task with pending approvals says so on its recovery view and links to the
  approvals page.
- `taskSummary` (`web/src/lib/plan-recovery.ts`) words a list entry from the
  panel's counts; it decides nothing.

The list is a way to find a task. Every decision is still made on the task's
recovery view and enforced there by the panel.

## Validation

- `server/phase18b_list_test.go` (`TestPlanOperatorTaskListIsTheOwnersOnly`):
  401 without a session, with a forged token and with a token of another
  password version; two own held tasks listed with their counts; another
  account's guarded task and an ordinary task never listed; consent state
  follows the records (expired, revoked); listing changes nothing.
- `web/src/lib/plan-recovery.test.mjs`: 6 tests (one new).
- Browser, shipped binary with the rebuilt embedded frontend, same fixture as
  18A (own held task 1, another account's guarded task 2, ordinary task 3):
  the page listed only task 1 under "Waiting for a decision (1)" with "held
  for recovery · 1 action(s) of uncertain outcome"; *Review task 1* loaded its
  recovery view; after a retry and a resume decision the entry read "1
  suspended call(s) · 1 approval(s) pending" and the recovery view showed the
  pending-approval notice.

## Regression results

| Suite | Result |
| --- | --- |
| `go test ./server` (PostgreSQL, fresh database) | pass, 314 s |
| `go test ./db` (PostgreSQL, fresh database) | pass, 285 s |
| Frontend `tsc --noEmit`, `biome lint`, all `test:*` scripts | pass |
| Frontend production build, embedded binary | pass |
| `TestPhase18ABrowserFixture` with the shipped binary (Podman, runner) | pass |

The change is one read-only query, one read-only route and page code, so the
race, sandbox and restart-harness suites of 18A were not repeated for it.

## Known limits

- The list is capped at 200 tasks and has no paging or search.
- Approvals are still decided on the approvals page, not on this one.

---

# Phase 18C: ARTEX's own tools on the guarded path

Continuation from `46007358`. Until now a guarded task was offered only
`fixture_*` tools. This phase lets a guarded task run with ARTEX's real
planner and worker tools, filtered by an admission table, against the mock
model in the shipped binary. The selector decision is unchanged: **NO-GO**.

## What changed

- `server/chatgpt_plan_tools.go`: the admission table `planGuardedTools`.
  Each admitted tool has one class:
  - *read* (graph, findings, traffic and file reads): may be entered again
    after an interrupted entry;
  - *state* (`add_intent`, `prove_goal`, `report_finding`, `record_fact`,
    `upsert_hypothesis`, `record_capability`, `report_planning_wait`,
    `TodoWrite`): journaled; an interrupted entry is of unknown outcome and
    holds the task;
  - *sandbox* (`Bash` only): acts solely through the sandbox dispatch with
    its journal, human approval, runner receipt and capture.
  A tool that is not listed is not offered. `planGuardedToolSet` only removes
  from the per-agent bindings, and logs what it removed.
- The replay-safe set used by the continuation journal is now derived from
  the table instead of a second hand-written list.
- Not admitted, with the reason recorded in the source: `WebFetch`,
  `WebSearch` (sent from the panel, not the sandbox), `add_task_scope`,
  `add_company_scope` (the model must not widen its own scope), `Write`,
  `Edit`, `MultiEdit`, `shell_*`, `Monitor`, background work, `Skill`,
  `ExecuteExtraTool`, MCP tools, custom tools, browser tools, and the
  planner's `kill_work`, `steer_work`, `sleep`, `wait_for_lease`.
- `agent.SetWebFetchWithheld` (`agent/webfetch.go`): `WebFetch` is added to a
  run after the tool resolver, so a filter in the resolver does not remove
  it. A guarded task with ARTEX tools is now not given it at all.
- `chatgptplan.CompatibilityConfig.AdmitTool`: the mock-only provider takes
  the caller's admission function for plain function names. The provider
  stays loopback-mock only. With ARTEX tools the provider's built-in fixture
  graph set is switched off, so the table is the only source of admission.
  A request refused before sending now logs which declaration was refused.
- Validation mode: `ARTEX_PLAN_VALIDATION_TOOLS=artex` (default `fixture`;
  any other value, or the setting without validation mode, stops startup).
  In this mode the always-ask approval rule is on `Bash`.

## Findings made while doing this

1. **`WebFetch` reached the planner after the admission filter.** The first
   run offered `WebFetch` to the planner although the table does not list it:
   the agents add it after the resolver. In sandbox-required mode it dials
   under the task's egress policy, but from the panel process, with no
   runner receipt and no capture lineage. Fixed as above; the harness mock
   now fails the test if a guarded task is offered `WebFetch`, `Write` or
   `add_task_scope`.
2. ARTEX's planner also has `Bash`. On the guarded path a planner `Bash` call
   goes through the same approval and sandbox dispatch as a worker's.

## Validation

- `server/phase18c_tools_test.go`:
  - `TestPlanGuardedToolSetOnlyRemoves`: 23 names that must be refused,
    order of the admitted ones kept.
  - `TestPlanReplaySafetyFollowsTheAdmissionTable`: only read and sandbox
    tools may be entered again; `Bash` is the only sandbox tool.
  - `TestPlanValidationToolsSetting`: accepted and refused settings.
  - `TestPhase18CArtexToolsShipped` (shipped binary, Podman, runner, mock
    model), three scenarios:
    - *completes*: `add_intent` → `Bash` (curl, approved by a human) →
      `traffic_search` → `report_finding` → `prove_goal`; one target
      request, one journal row, one admission, receipt `completed`, one
      capture bound to the finding, lineage true, goal met.
    - *interrupted state write is held*: panel killed after `report_finding`
      wrote and before its result was stored; the restarted panel marks the
      call uncertain, holds the task, refuses resume and ordinary resume;
      still one finding, one target request.
    - *interrupted Bash before approval*: panel killed with the approval
      pending; after restart the call is classified never started, entered
      again, approved, and the task finishes with one target request.

## Regression results

One sequence on the final tree, same environment and commands as the 18A
table above, each suite on a fresh database.

| Suite | Result |
| --- | --- |
| Frontend type check, lint, all `test:*` scripts, production build | pass |
| Go build (plain and `embedui`), `go vet` of every package | pass |
| gofmt | every file of this phase clean; the one file noted in 18A is unchanged |
| `go test ./server` | pass, 257 s |
| `go test ./db` | pass, 290 s |
| `./agent ./intercept ./guard ./evidence ./traffic` (PostgreSQL) | pass |
| All other packages, no database (includes `./chatgptplan`) | pass |
| Race: small packages, `./db`, `./agent`, `./server` (3 iterations) | pass |
| Sandbox, Podman | 150 pass, 0 fail, 2 skipped (Kubernetes) |
| Model-driven, Podman | pass |
| Restart harness, re-executed test binary (fixture tools) | 23 pass, 0 fail |
| **Restart harness, shipped binary**, fixture tools plus the three ARTEX-tool scenarios | **27 pass, 0 fail, 366 s** |
| Panel container SIGKILL | pass |

Not run: Kubernetes sandbox tests, any live-model test, a browser run (no
page change in this phase).

## Known limits

- Mock model only. No tool in the table has been driven by a live model.
- `Bash` runs whatever command the model writes, inside the sandbox. What it
  can reach is decided by the sandbox egress policy (covered by the sandbox
  suite), not by this phase; no out-of-scope `Bash` request was added to the
  restart harness.
- Capture and finding evidence were exercised for one plain HTTP GET.
- The admission table is fixed in source; there is no operator setting to
  widen it, by design.
- (Closed in 18F: fixture-tool mode no longer offers `WebFetch` either, and
  an out-of-scope `Bash` request is in the harness.)

---

# Phase 18D: query strings and request bodies in scoped evidence

Continuation from `86febc38`. Since Phase 15 a scoped capture was complete,
and so usable as finding proof, only for a request with no query string and
no body. Almost every real request has one or the other. This phase keeps
them when they pass a credential screen. The selector decision is unchanged:
**NO-GO**.

## What changed

- `capture/screen.go`:
  - `QueryAdmitted`: a query string of at most 4096 bytes whose parameter
    names do not suggest a credential (`pass`, `token`, `key`, `auth`,
    `secret`, `session`, `sig`, `code`, `csrf`, ... as substrings) and whose
    values are not a JWT, an authorization scheme, or an unbroken token of 32
    characters or more.
  - `BodyAdmitted`: a body of at most 64 KiB that is
    `application/x-www-form-urlencoded` or `application/json`, screened the
    same way (JSON at any depth up to 32). Any other content type is refused,
    because nothing can be said about what it holds.
- `sandbox/proxy.go`: the proxy keeps the query and the body in the exchange
  when both pass; otherwise it drops both, as before, and the exchange is
  incomplete with a reason. An incomplete exchange never carries a query or a
  body. What is sent to the target is never changed.
- A request body is read whole by the proxy before it is forwarded, and only
  when its length is declared and at most 64 KiB. A body of unknown length
  (chunked) or a larger one is forwarded untouched and the exchange is
  incomplete. A body shorter than its declared length is answered with 400
  and not forwarded.
- `traffic/scoped.go`: the panel's ingest applies the same screen itself and
  refuses an exchange whose query or body does not pass, a body or query on
  an incomplete exchange, user information, a fragment, and a bare `?`.
- Request headers are unchanged: still the narrow allowlist, and any other
  header (`Authorization`, `Cookie`, custom headers) still makes the exchange
  incomplete.
- Egress proxy image for the tests: `artex-egress-proxy:phase18d`, built from
  this tree with `Dockerfile.egress-proxy`.

The rule that an incomplete exchange is never finding proof is untouched.
The change widens what can be captured whole; it does not accept anything
that was dropped.

## Validation

- `capture/screen_test.go`: admitted and refused queries and bodies.
- `sandbox/capture_request_parts_test.go`
  (`TestScopedProxyKeepsScreenedQueryAndBody`): five requests kept whole
  (GET with query, an SQL-injection-style probe value, form POST, JSON POST
  with query, JSON PUT); eight dropped (password and `code` in the query, an
  opaque 40-character value, credential in form and JSON bodies, `text/plain`,
  multipart, a body over 64 KiB), each with no `?` and no body in the stored
  exchange; the target still received every request unchanged.
- `traffic/scoped_test.go` (`TestScopedIngestScreensQueryAndBody`): the
  ingest accepts a screened query and body and shows them in the stored
  request, and refuses ten forged exchanges.
- `sandbox/execution_capture_podman_test.go`
  (`TestExecutionCaptureLineagePodman`, real Podman, runner and proxy
  container): `curl -d 'name=alice&text=hello' '.../a5?id=7&sort=name'` is
  captured complete, the stored request shows query and body, and a finding
  bound to it verifies through the lineage gate; `-d 'user=a&password=...'`
  is incomplete, its body is not stored, and it is refused as evidence. The
  existing `?secret=1` case is still incomplete.
- The shipped-binary ARTEX-tools scenario now requests
  `...?id=7&view=full` and still ends with a complete bound capture and the
  goal met.

## Defect found by the regression run and fixed

The first version recorded the body through a tee on the outgoing stream. A
target that answers before it has read the request lets the proxy finish
while the body is still being sent, so the recorded body could be partial:
`TestExecutionCaptureLineagePodman` failed in the first full run with an
incomplete capture for the form POST. A partial body recorded as the request
would have been wrong evidence. The proxy now reads the body first (above).
`TestScopedProxyRecordsBodyWhenTargetAnswersEarly` (200 requests to a target
that never reads the body, under `-race`) and
`TestScopedProxyDoesNotRecordChunkedBody` cover it; the Podman test then
passed five times in a row before the regression was repeated from the start.

## Regression results

Second full sequence, after the fix above, each suite on a fresh database.

| Suite | Result |
| --- | --- |
| Frontend type check, lint, all `test:*` scripts, production build | pass |
| Go build (plain and `embedui`), `go vet` of every package | pass |
| gofmt | every file of this phase clean; the one file noted in 18A is unchanged |
| `go test ./server` | pass, 270 s |
| `go test ./db` | pass, 290 s |
| `./agent ./intercept ./guard ./evidence ./traffic` (PostgreSQL) | pass |
| All other packages, no database (includes `./capture`, `./chatgptplan`) | pass |
| Race: small packages (includes `./sandbox`, `./traffic`), `./db`, `./agent`, `./server` | pass |
| Sandbox, Podman, proxy image `phase18d` | 153 pass, 0 fail, 2 skipped (Kubernetes) |
| Model-driven, Podman | pass |
| Restart harness, re-executed test binary | 23 pass, 0 fail |
| Restart harness, shipped binary | 26 pass, **1 fail** in the full sequence; 27 pass, 0 fail when repeated after the test fix below |
| Panel container SIGKILL | pass |

The one failure was `TestPhase18AProviderRestoredAfterRestart`: the task had
its goal met and every count correct, and the test read the task status in
the moment before it was marked done. The test stopped waiting as soon as
the goal was met *or* the task was done; it now waits for both (the same
condition was corrected in the three 18C scenarios). No product code changed
for it. The shipped-binary harness was then run again in full: 27 pass.
The first full sequence of this phase had one other failure, the defect
described above.

Not run: Kubernetes sandbox tests, any live-model test, a browser run (no
page change in this phase).

## Known limits

- The screen is by name and shape. It errs toward dropping: `keyword=`,
  `page_code=` or a 32-character hash as a value make the exchange
  incomplete. It cannot recognise a secret under an innocent name with a
  short value; such a value would be stored in the panel's traffic store,
  where the model's own command (which contains it) is already stored in the
  tool-call journal.
- Request headers outside the allowlist still make an exchange incomplete,
  so an authenticated request (cookie or bearer) is still not finding proof.
  This is the main remaining evidence limit for real targets, together with
  HTTPS.
- HTTPS is unchanged: `CONNECT` is not decrypted and never counts as
  evidence. No decision on HTTPS evidence was taken in this phase.
- Multipart, XML and plain-text bodies are not admitted.
- Kubernetes still has no capture path.

---

# Phase 18E: model request budget

Continuation from `aa5537d5`. A guarded task draws on a subscription, so
nothing outside ARTEX stops a task that keeps asking the model. This phase
counts every model request of a guarded task before it is sent and stops at
a per-task limit. The selector decision is unchanged: **NO-GO**.

(The earlier milestone list called 18E "production provider, offline". That
was not done: see "Not done" below. This phase took the metering half of the
former 18F instead, because it could be built and validated without a live
endpoint.)

## What changed

- Migration `0043_chatgpt_plan_model_budget.sql` (new; 0037–0042 untouched):
  - `chatgpt_plan_model_budgets`: the budget a task is created with; one row,
    never changed.
  - `chatgpt_plan_model_requests`: one row per model request, written before
    the request is sent; finished once (`sent` → `completed` or `failed`)
    with the token usage the provider reported; kept while the task exists.
  - `chatgpt_plan_model_budget_extensions`: the owner's decisions to allow
    more requests; append-only.
- `db/chatgpt_plan_budget.go`: `ReserveChatGPTPlanModelRequest` (serialized
  per task, so concurrent conversations cannot pass the limit together),
  `FinishChatGPTPlanModelRequest`, `ChatGPTPlanModelUsageOf`,
  `SetChatGPTPlanModelBudget`, `ExtendChatGPTPlanModelBudget`. A guarded task
  with no budget row has the default of 300 requests; none is unmetered.
- `agent/continuation.go` (`metered`): every request the guarded provider
  would send is reserved first. If it cannot be counted it is not sent. When
  the budget is used the task is held with a recorded reason and the model
  is not asked. A request counts whatever became of it (failed, interrupted,
  process killed).
- `POST /api/chatgpt-plan/tasks/{id}/recovery/budget`
  (`chatgptPlanExtendBudget`): owner only, explicit consent, 1 to 1000
  requests, a justification, and consent that is current for the login
  session. It records the extension and nothing else.
- The recovery view carries `model_usage`; the operator page shows requests
  used of the limit and reported tokens, and, for a held task, the extension
  form.
- Validation tasks accept `max_model_requests` (1 to 1000) at creation.

## Validation

- `db/chatgpt_plan_budget_test.go`
  (`TestPlanModelRequestBudgetIsAHardLimit`): default budget; budget set once
  and not changeable; 20 concurrent reservations against a budget of 5 give
  exactly 5 rows and 15 refusals; a request is finished once; finished rows
  and extensions cannot be changed; request rows cannot be deleted while the
  task exists; eight refused extensions record nothing; an accepted one
  raises the limit by exactly its amount.
- `server/phase18e_budget_test.go`:
  - `TestPlanOperatorBudgetExtension`: 401, 403 for another owner's task,
    six bad bodies 400, accepted extension, the held task otherwise
    untouched, 409 under expired consent.
  - `TestPhase18EModelBudgetShipped` (shipped binary, Podman, runner, mock
    model), budget 5: the task is held after exactly five model requests with
    the reason "model request budget (5 of 5)"; five seconds later the mock
    has still served five; resuming without an extension asks nothing; after
    an extension of 20 and a resume the task finishes (goal met, lineage
    true) with one target request, one approval and one finding in total, and
    the metered request count equals the number the mock served.
- Browser, shipped binary with the rebuilt embedded frontend: the page showed
  "3 of 300 used · 40 input and 24 output tokens reported"; the button stayed
  disabled with an empty form and with 5000; an extension of 15 gave "3 of
  315 used · … · extended 1 time(s)" and cleared the consent box; direct
  requests for another owner's task and an ordinary task returned 403,
  without consent and with 100000 returned 400; the task was still held and
  its call still uncertain.

## Regression results

One full sequence on the final tree, each suite on a fresh database; all
passed on the first run.

| Suite | Result |
| --- | --- |
| Frontend type check, lint, all `test:*` scripts (plan-recovery: 7 tests), production build | pass |
| Go build (plain and `embedui`), `go vet` of every package | pass |
| gofmt | every file of this phase clean; the one file noted in 18A is unchanged |
| `go test ./server` | pass, 300 s |
| `go test ./db` (applies migration 0043) | pass, 295 s |
| `./agent ./intercept ./guard ./evidence ./traffic` (PostgreSQL) | pass |
| All other packages, no database | pass |
| Race: small packages, `./db`, `./agent`, `./server` (3 iterations) | pass |
| Sandbox, Podman | 153 pass, 0 fail, 2 skipped (Kubernetes) |
| Model-driven, Podman | pass |
| Restart harness, re-executed test binary | 23 pass, 0 fail |
| Restart harness, shipped binary (fixture tools, ARTEX tools, budget) | 28 pass, 0 fail, 399 s |
| Panel container SIGKILL | pass |
| Browser | manual run, above |

Every guarded task in these suites now runs metered, including the ones that
set no budget (default 300).

Not run: Kubernetes sandbox tests, any live-model test.

## Not done

- **Production provider.** No code talks to the real Responses endpoint with
  tools. It was left out deliberately: without a live run there is nothing
  to validate such code against except the public description of the
  preview, and the first request it would send from this workflow would be a
  live one. It needs the account owner present.
- Token usage is recorded as the provider reports it and is not a limit. Only
  the request count is enforced.
- The budget is per task. There is no per-account or per-day limit, and no
  reading of the subscription's own remaining quota.
- Requests replayed from the continuation journal after a restart are not
  counted again (no model is contacted); requests of the mock provider that
  the harness cut are counted as failed.

---

# Phase 18F: two limits of 18C closed

Continuation from `9533099b`. The selector decision is unchanged: **NO-GO**.

- **`WebFetch` is withheld from every guarded task**, not only in the
  ARTEX-tools mode (`server/chatgpt_plan_validation.go`). The fixture-tool
  mode used to leave it offered. The harness mock now fails any shipped-binary
  scenario in which a guarded task is offered `WebFetch`, `Write` or
  `add_task_scope`; none was.
- **An approved `Bash` request outside the task's scope reaches nothing**
  (`TestPhase18CArtexToolsShipped/approved_Bash_out_of_scope_reaches_nothing`):
  the mock model asks for `curl http://192.0.2.77/outside`, a human approves
  it, the runner executes it (one journal row, one admission, receipt
  `completed`), the sandbox egress policy refuses the connection, and the
  task ends with no target request, no complete capture, no finding and the
  goal open. Approval is not scope.

## Results

| Suite | Result |
| --- | --- |
| Shipped-binary harness: 13 restart, 6 retry, consent, provider, 4 ARTEX-tool, budget scenarios, plus the validation-mode and admission unit tests | 35 pass, 0 fail, 326 s |
| `go test ./server` (fresh database) | pass, 261 s |
| `go vet`, gofmt of the changed packages | clean |

The other suites of the 18E table were not repeated: the change is one hook
registration in validation mode and test code.
