# Phase 17F: authenticated operator retry and the operator resume workflow

Continuation from `b73e79cc` on `feature/chatgpt-plan-provider`.

## Decision

**GO for the Phase 17F scope: an authenticated operator can resume a held
guarded task, and can authorize a retry of an action whose outcome is
uncertain as a new, linked attempt. Both were validated against a real panel
process, the built runner, rootless Podman and PostgreSQL, and the six Phase
17E restart checkpoints still pass.**

**NO-GO, unchanged, for exposing the ChatGPT Plan provider in the task
selector.** The provider remains hidden. The only `web/` change is the
restricted operator page described below; no selector, provider list or
routing file changed. Migrations 0037, 0038 and 0039 are byte-identical; 0040
is new.

No live OpenAI inference, production service or non-synthetic target was
used. Model traffic came from the mock Responses server in the test process;
the target is the counting listener on the isolated address.

## Operator retry

### What a retry is

A retry never touches the uncertain execution. It is a **new intent** whose
worker conversation starts with a stored model response that re-issues the
original tool with the original argument bytes under a new tool-use id
(`<original id>_retry<attempt id>`). The model is not asked. Because the
re-issued call is an ordinary journaled call of a new intent, it passes every
gate an ordinary call passes, each with a new identity:

| Gate | Original | Retry |
| --- | --- | --- |
| Intent | unchanged, set `blocked` ("superseded") | new intent, linked by the attempt row |
| Model response / tool call | call stays `uncertain` forever; response closed | new response, new tool-use id |
| Human approval | kept as recorded | a new pending approval; the original approval is not reused |
| Action journal, action key | `plan-intent-<original>` | `plan-intent-<retry>` |
| Runner execution | receipt stays `started`; the runner refuses start and cancel | new execution id, reserved then started once |
| Admission, capture session, lineage | kept | new rows keyed by the new intent |

`chatgpt_plan_retry_attempts` (migration 0040) links the two: original
response, tool-use id, intent and execution id, the receipt state the operator
saw, both digests, the retry intent/response/tool-use id, the operator, login
session version, run, justification, acknowledgement, consent, the digest of
what was reviewed, authorization and expiry time, and — set once, at
admission — the retry's execution id. Unique constraints allow one attempt per
original call and per original intent. The row cannot be updated except for
that one-time binding and cannot be deleted except with its task.
`chatgpt_plan_operator_decisions` is an append-only record of every resume and
retry decision, accepted or not.

### Authorization (`POST /api/chatgpt-plan/tasks/{id}/recovery/retry`)

One transaction (`db.AuthorizeChatGPTPlanRetry`), holding the task row lock:

1. The caller is the task's immutable owner, in the login session the task's
   consent was given under, and that consent is neither revoked nor expired.
2. The task is held and stopped in this panel process.
3. The named call is `uncertain`, went through the sandbox dispatch, and has no
   attempt. An existing attempt is reported as such (409) whatever else changed.
4. No other call of the same response is unresolved.
5. The admission in PostgreSQL names the execution whose receipt the panel
   just read from the runner; the receipt matches task, action key and request
   digest, and its state is `started` or `not_executed`. `completed`,
   `reserved`, a missing receipt, an unreadable runner or any mismatch block.
6. No operator assessment records the action as completed.
7. The request carries `acknowledge_duplicate_effect: true`, `consent: true`,
   a justification, and `review_digest` — the SHA-256 of the outcome and
   evidence the recovery view displayed (call, reason, execution id, runner
   receipt, capture evidence, assessment). If what it names has changed since
   it was displayed, the decision is refused.

On success the transaction inserts the new intent, the re-issued response and
call, the attempt and the audit row, blocks the original intent and closes the
original response. **It runs nothing and does not release the hold.** The
response says so (`executed: false`, `hold_released: false`).

### What still has to happen before anything runs

1. A separate operator **resume** decision (below).
2. A fresh **human approval** of the re-issued call.
3. The retry gate at dispatch (`dispatchRetryAttempt`), which re-checks at the
   last moment: the call is the attempt's call; the request digest computed
   now — command, arguments, scope and limits — equals the digest of the
   originally admitted request; the original receipt is still in the state the
   operator saw; the attempt has not lapsed (one hour); the login session
   version is the authorizing one; consent is current; exactly one human
   approval exists for this tool-use id. Any failure blocks the call, holds
   the task again and starts nothing.

There is no automatic retry anywhere: reconciliation classifies, it never
re-issues.

## Resume API and operator page

| Route | Purpose |
| --- | --- |
| `GET /api/chatgpt-plan/tasks/{id}/recovery` | Read-only view: held/paused/owner, every suspended or uncertain call with its arguments, recovery classification, runner receipt (or why it could not be read), capture evidence, operator assessment, retry eligibility with each blocking reason, retry attempts, recovery blocks, resume claims and operator decisions. Writes nothing; classification is a dry run of the reconciliation a resume would perform |
| `POST …/recovery/resume` | Body `{decision:"resume", justification}`. Runs `resumeGuardedPlanTask`: continues calls that provably never started, answers calls that provably completed, and refuses (409) while any call is uncertain |
| `POST …/recovery/retry` | Above |

All three require a current login session (401 otherwise) and the task's
owner (403 otherwise, including for unknown and unguarded tasks, so task ids
cannot be probed). Decision bodies reject unknown fields. Operator decisions
in one panel are serialized.

Each call in the view carries one of: `safe_resume`, `retry_decision`,
`superseded`, `blocked`, `none`. The page
(`/system/intercept/reconciliation`, linked from the approvals page) renders
them differently: the resume box states that it never runs an uncertain
action and is disabled while the panel does not offer resume; the retry form
appears only on a call the panel marked eligible, shows the recorded outcome,
receipt and evidence first, and enables its button only with a justification
and both checkboxes (duplicate-effect acknowledgement, consent). The request
bodies are built by `web/src/lib/plan-recovery.ts`, which returns nothing
unless the decision is complete and never upgrades what the panel said.

Ordinary paths do not bypass this: `POST /api/tasks/{id}/control` (`resume`,
`resume_planning`) is refused while a guarded task has anything unreconciled;
intent rerun routes do not reopen a dispatched intent; a superseded intent is
excluded from re-claim. One gap was closed here: a resume in a panel process
that has no guarded provider for the task is now refused instead of releasing
the hold (see "Defects").

## Validation

### Real processes (`TestPhase17FOperatorRetry`, `server/phase17f_retry_test.go`)

Same parts as the 17E harness (table in the 17E section below): panel as its
own OS process killed with SIGKILL, built `artex-runner`, rootless Podman
worker and proxy, PostgreSQL, counting target, mock model. Every scenario
first reaches checkpoint 4 — the target performed the operation, the panel is
killed before hearing of it — and restarts the panel. Everything the operator
does afterwards goes through the HTTP routes with a login-session token.

| Scenario | Result |
| --- | --- |
| Retry runs as a new linked attempt | First resume refused, call recorded `uncertain`. View shows receipt `started` and the admitted execution id. Ordinary `/control` resume: 409. Eight concurrent retry decisions: one 201, seven 409, one attempt; a ninth click: 409 "already exists". After the decision alone: target operations 1, admissions 1, hold kept, no model request. After resume: a new pending approval, still nothing run. After approval: goal met; target operations 2; two approvals, two journal rows, two admissions with different execution ids; original receipt `started`, retry receipt `completed`; the runner refuses to start or cancel the original; original call still `uncertain`, original intent `blocked`; one sealed exclusive capture session for the retry; finding bound, lineage complete, stored as verified. The model issued the HTTP tool call once |
| Panel killed after the retry decision, then approval denied | Attempt survives the restart unadmitted and is shown as safe to resume. After resume and a **denied** approval: target operations 1, admissions 1, no retry execution, no finding |
| Panel killed after the retry was admitted, before it started | At the kill: two admissions, retry receipt `reserved`, original `started`, target operations 1. New panel classifies the retry as never started; resume starts **the same** retry execution; it completes once (target operations 2) |
| Scope changed after the decision | An address is added to the task's scope through the panel. After resume and approval the gate refuses ("scope changed"): task held, target operations 1, admissions 1 |
| Original receipt gone | The runner ledger is deleted and the runner restarted after the decision. The gate refuses: task held, nothing run |
| Consent revoked after the decision | Operator resume: 409; ordinary resume: 409; hold kept, no model request, nothing run |

### HTTP and database tests (PostgreSQL, in-process durable runner)

`server/chatgpt_plan_operator_test.go`:

- No session, a forged token and a token of another password version: 401 on
  all three routes. Another owner's task, an unknown task, an unguarded task:
  403. Malformed, implicit or over-specified decisions: 400. None of these
  creates an audit row or changes anything.
- After a password change the old token is 401 and the new session cannot act
  on the old consent: retry not offered, retry and resume 409, both recorded
  as `blocked`.
- Retry blocked for: missing acknowledgement; missing consent; missing or
  wrong review digest; receipt `completed`; receipt `reserved`; no runner
  receipt for the admitted execution; an assessment of `confirmed_completed`;
  evidence changed between display and decision; a call named under another
  task of the same owner; revoked consent; a task that is not stopped.
- Twelve concurrent retry decisions: one attempt, one `accepted` and the rest
  `refused` in the audit. The decision leaves hold, admissions and the
  original receipt untouched; `Execute` and `Cancel` on the original execution
  fail. The view then shows the original as `superseded` and the re-issued
  call as `safe_resume`. Resume without a guarded provider in the process:
  409, hold kept. Resume with it: 200, recorded with operator and
  justification.

`db/chatgpt_plan_retry_test.go`: authorization is refused for a missing
acknowledgement, consent, justification or review digest; another actor or
login session; a receipt that was not read, belongs to another execution or
task, or is `completed`, `reserved` or unknown; a call of another task or an
unknown call; a task that is not held; an action assessed as completed; and
revoked consent — leaving no attempt and no new intent. 16 concurrent
authorizations produce one attempt. The original call, response, intent,
admission and journal rows are unchanged and cannot be updated; the attempt
row is immutable. Admission binding is refused before the journal row exists,
without a human approval of the re-issued call (the original call's approval
and a rule decision do not count), for a changed request digest, another
session, another call, the original execution id, another intent, a lapsed
attempt, a second execution, and after consent is revoked. Not covered at
this level: expiry of the task consent itself, and a call that is uncertain
but was never dispatched (the latter is refused in code and shown as blocked
in the view; no test builds that state).

`web/src/lib/plan-recovery.test.mjs`: the retry body is built only from a
complete decision on a call the panel marked eligible.

### Phase 17E restart checkpoints, rerun

`TestPhase17ERestartCheckpoints`, all 13 scenarios including the six
checkpoints, passed in the same run as the 17F scenarios (see below).

## Regression results

All runs used the disposable PostgreSQL container, one fresh database per
suite.

| Suite | Result |
| --- | --- |
| `TestPhase17FOperatorRetry`, 6 scenarios, real panel process / runner / rootless Podman | Pass, 83.4 s |
| `TestPhase17ERestartCheckpoints`, 13 scenarios (six checkpoints included), same run | Pass, 166.5 s (17E run of record: 164.9 s) |
| Full `./server` with PostgreSQL, run alone | Pass, 299.2 s (17E: 278.4 s; three new HTTP test functions) |
| `./db` with PostgreSQL, including migration replay with 0040 | Pass, 301.4 s |
| `./agent`, `./intercept`, `./guard`, `./evidence`, `./traffic` with PostgreSQL | Pass (98.7 s, 31.5 s, 12.1 s, 14.2 s, 40.5 s) |
| All Go packages without PostgreSQL (`./server` excluded, run above) | Pass, 30 packages with tests |
| `-race`: `./intercept`, `./sandbox`, `./traffic`, `./evidence`, `./chatgptplan` | Pass |
| `-race`: `./db` Plan, lineage, retest, continuation and retry tests | Pass, 61.1 s |
| `-race`: `./agent` continuation, Plan and capture tests | Pass, 47.4 s |
| `-race`: `./server` Plan (operator routes included), guarded, queue, resume and verification tests, 3 iterations | Pass, 188.0 s |
| `./sandbox` against rootless Podman | Pass: 145 passed, 2 Kubernetes tests skipped; the two runner-binary tests (`TestExecutionCaptureLineagePodman`, `TestExecutionRunnerProcessRecoveryPodman`) were skipped in that run for a missing variable and passed in a separate run |
| Model-driven Podman tasks (`TestPhase16ModelDrivenPodmanHTTP`, `TestPhase17DModelDrivenLineagePodman`) | Pass |
| Panel container SIGKILL (`TestPhase17PanelProcessRecovery`), `cmd/artex` built from this tree, real runner container | Pass |
| Frontend, Node 22.23.3 | `tsc --noEmit` passed; `biome lint` reports no error and nothing new in the changed files. All 21 `test:*` scripts pass, among them auth 40, provider compatibility 10, scope approval 11, task egress 5, traffic stream 7, reducers 156, i18n 11, and the new `test:plan-recovery` 3 (added to the CI `web` job). No browser or visual check |
| `gofmt`, `go vet`, `git diff --check` | Clean |

One test case (a lapsed retry attempt is refused admission) was added to
`db/chatgpt_plan_retry_test.go` while the full `./db` run was in progress; the
retry tests were rerun with it on a fresh database and pass.

Not run: the restart and retry harnesses under `-race` (17E "Known limits"),
Kubernetes sandbox tests, `next build`, any browser check, any live inference.

## Defects found and fixed while validating

- `resumeGuardedPlanTask` could release the hold in a panel process that had
  never been given the task's guarded provider. Unreachable before (no route),
  reachable through the new resume route. It now refuses, and the view says
  why.
- A repeated retry decision after the task had moved on was reported as "task
  not held" instead of as the existing attempt.
- A superseded intent could have been re-claimed by the resumable-intent
  query. It is now excluded.
- Harness only: the mock model picked the oldest intent and capture, and the
  target's hold map kept a released entry.

## Known limits

- The killed panel process is still the server package in a re-executed test
  binary, not `cmd/artex` (17E section).
- Only an action that went through the sandbox dispatch can be retried. An
  uncertain call of any other tool stays blocked.
- One attempt per uncertain action. If the retry is refused at the gate
  (scope, receipt, lapse, session, consent) the task is held and that action
  cannot be authorized again; if the retry's own outcome becomes uncertain it
  is a new uncertain action and can be retried by a new decision.
- Task consent cannot be renewed. Once it is revoked or its hour has passed,
  resume and retry are blocked for that task for good; the retry's "fresh
  consent" is the operator's explicit consent in the current session on top of
  the still-valid task consent, not a new task authorization.
- The retried request must equal the original one. A task whose scope
  legitimately changed cannot have the action retried.
- The model sees the retry as a new intent; the original conversation ends
  with the superseded intent and is not told the retry's result.
- The operator page was type-checked, linted and its decision logic unit
  tested. It was not exercised in a browser, and its text is English only.
- The operator must load a task by id; there is no list of held tasks.
- Decisions are serialized per panel process; across processes the database
  transaction and the ownership claim are the guard.
- Remaining 17E limits (output digest only, sub-agent sessions, approval
  timeout restart, takeover needs a restart, no streaming, no `-race` on the
  restart harness) are unchanged.

## What is still open

1. The checkpoints and the retry scenarios against the shipped `cmd/artex`
   binary, which needs a decision on how a hidden provider is reached in a
   deployed panel.
2. Any validation with real ChatGPT Plan inference. None was run, by
   instruction.
3. A browser-level check of the operator page, and a way to renew consent for
   a held task.
4. An operator path for a conversation whose provider failed after a restart.

## Go / no-go

**GO** for operator retry and the operator resume workflow as described.

**NO-GO** for enabling or exposing the ChatGPT Plan provider in the selector.

## Reproduction

As for 17E (below), with
`-run 'TestPhase17FOperatorRetry|TestPhase17ERestartCheckpoints' -timeout 60m`.
HTTP and database tests need only `ARTEX_PG_DSN`:
`go test ./server -run TestPlanOperator` and `go test ./db -run TestPlanRetry`.

---

The remainder of this document is historical. Where it conflicts with the sections above, the sections above are current.

# Phase 17E: durable tool continuation and the six panel restart checkpoints

Continuation from `a34fdba7` on `feature/chatgpt-plan-provider`.

## Decision

**GO for the Phase 17E scope: all six restart checkpoints pass against a real
panel process killed with SIGKILL and restarted on the persisted database.**

**NO-GO, unchanged, for exposing the ChatGPT Plan provider in the task
selector.** The provider remains hidden, no `web/` file changed, and
migrations 0037 and 0038 are byte-identical. What still blocks exposure is
listed under "What is still open".

No live OpenAI inference, production service or non-synthetic target was
used. All model traffic came from a mock Responses server inside the test
process.

## What the restart test is, and what it is not

`TestPhase17ERestartCheckpoints` (`server/phase17e_restart_test.go`) runs, per
scenario:

| Part | Real or mock |
| --- | --- |
| Panel | Real operating-system process: `Manager`, `Server`, `Engine`, interceptor, traffic index and evidence store, started the way `cmd/artex` starts them. Killed with `SIGKILL`; the wait status is checked to be "signaled, SIGKILL" |
| Runner | The built `artex-runner` binary as its own process, with its SQLite execution ledger |
| Worker and egress proxy | Rootless Podman containers created by that runner |
| Database | Disposable PostgreSQL, one fresh database per run; read directly by the test for every assertion |
| Target | HTTP listener on the isolated address `192.168.122.1`, counting operations per scenario path |
| Model | Mock OpenAI Responses endpoint in the test process. It is stateless: it decides from the request and from PostgreSQL, so it behaves the same for every panel process, and it counts how often it issued the HTTP tool call |

One limit must be stated plainly. The panel process is the test binary
re-executed as `TestPhase17EPanelChild`, not the shipped `cmd/artex` binary.
The shipped binary has no way to bind the guarded Plan provider to a mock
endpoint, and adding one would create a production path to a provider that
must stay hidden. The process is a real one, with its own PID, memory,
database connections and advisory locks, and it dies from a real SIGKILL; but
its `main` is the test helper, and the fixture tools (`fixture_http_get`,
`fixture_traffic_search`, `fixture_report_finding`, `fixture_prove_goal`) are
the ones the Phase 16 and 17D model-driven tests use. Nothing after the
restart is seeded: the second process receives only the database, the data
directory and the runner address.

The fault points are in package `faultpoint`. `faultpoint.Hit` is a no-op
unless a test called `faultpoint.Set`; no production code calls `Set`. At a
barrier the child writes a marker file and blocks forever, and the parent
kills it.

## Durable continuation

### Stored state (migration 0039, additive)

| Table | Holds |
| --- | --- |
| `chatgpt_plan_model_responses` | Every model response that requests a tool, stored before the agent loop sees it: the message, its digest, the conversation (`session_id`), and a snapshot of run id, actor, account, profile and model taken from the immutable task identity. At most one open response per task and conversation |
| `chatgpt_plan_tool_calls` | One row per requested call: tool-use id, tool name, the original arguments as text, their digest, state, intent, whether the action journal was written for it, number of entries into the tool body, and the result the model was told |
| `chatgpt_plan_resume_claims` | Who took the task and what recovery concluded: instance, database backend PID, actor, login-session version, run, outcome and detail |
| `chatgpt_plan_recovery_blocks` | Append-only reasons a task could not continue |

Triggers make identity and argument columns immutable and allow call states to
move only `received → executing → completed | uncertain`. `uncertain` is
terminal. No OAuth token is stored in any of these tables; the provider reads
the credential from the sealed credential row each time, as before.

### Ownership

A panel process owns a guarded task by holding a PostgreSQL session advisory
lock for it on a dedicated connection (`ClaimChatGPTPlanTask`). The lock dies
with the process, so there is no lease to expire or steal. Consent is checked
again on the locked session. Every claim is checked against the run, the
actor and the login-session version of the task's authorization.

- A second process that asks for the same task gets
  `ErrChatGPTPlanTaskClaimed`.
- A panel that starts while another live panel owns a guarded task leaves that
  task untouched: no hold, no intent reset, no run.
- Provider and tool wrappers check that the claim is still alive before every
  model request and every tool entry.

### Model side

The guarded provider is wrapped (`agent.Continuation.Provider`). While a stored
response of the conversation has a call without a recorded result, the wrapper
returns the stored message, with the arguments byte for byte as the model sent
them and zero usage, and does not contact the model. A new response is
requested only when every call of the previous one has a result, and not while
another conversation of the same task still holds a call suspended by an
earlier process. A tool request in a conversation without a durable session id
is refused.

Streaming is buffered for guarded tasks: the response is stored whole before
any of it reaches the agent loop.

### Tool side

Every tool of a guarded session is wrapped. On entry the call must match the
stored one (tool, argument digest, intent). Then:

| Stored state | Action |
| --- | --- |
| `completed` | Return the recorded result. The body does not run |
| `uncertain` | Hold the task. The body does not run |
| `executing`, entered by an earlier process, action journal written | Enter the body; the dispatch decides from the runner receipt (below) |
| `executing`, entered by an earlier process, no journal row, tool known to only read (`Bash`, `Read`, `LS`, `traffic_search`, `traffic_get`; `Bash` acts only through the dispatch) | Enter the body again |
| `executing`, entered by an earlier process, any other tool | Mark `uncertain`, hold the task |
| `received` | Enter the body |

A body interrupted by cancellation records nothing. A result that cannot be
stored holds the task instead of continuing on a result a restart would lose.

### Approval

A restarted call does not raise a second approval request. `HandleAsk` looks
for the request this call already raised: same task, tool, tool-use id and
argument digest, exactly correlated, created after the still-open stored
response (`ChatGPTPlanCallApproval`). A pending request gets a new in-memory
waiter on the original row; an allowed one lets the call proceed to the next
gate; a denied one is returned as denied. Two matches are an error. The
approval timeout restarts in the new process.

### Dispatch and runner session

The action journal row and the runner admission of a call are written once.
When the same call is entered again, `resumeGuardedDispatch` reads the runner's
receipt for the admitted execution and re-verifies admission, consent and the
request digest:

| Runner receipt | Class | Action |
| --- | --- | --- |
| `reserved`, matching | never started | Start that execution, once. No new reservation |
| `completed`, matching | confirmed completed | Never run again. Rebuild the capture-session row from the receipt if the panel had not stored it. The model is told the action completed and that its output was not retained |
| `started` | uncertain | Mark the call `uncertain`, hold |
| `not_executed`, unknown state, no receipt | uncertain | Hold |
| Receipt for another execution, task, action key or request digest | uncertain (contradictory) | Hold |
| Runner unreachable | unavailable | Hold; nothing is marked, so a later attempt can decide |

The capture-session row is rebuilt only from the receipt of the admitted
execution: it is keyed by that execution id and carries the worker id, proxy
id, and the exclusive and sealed flags the runner persisted. No HTTP capture
is consulted to decide ownership. A receipt without worker and proxy writes
nothing, and the finding then stays blocked by the 0038 verifier.

### Resume

`Server.resumeGuardedPlanTask` is the only way a held guarded task runs again.
It authenticates the caller, claims the task, requires it to be paused,
reconciles every suspended call without contacting the model or running
anything, and only if nothing is blocked releases the hold on the claim's own
database session (which re-checks consent and that no call is uncertain) and
admits the task. Ordinary task control still refuses a held task. An intent
whose action was dispatched can be claimed again only for a task that a live
process owns, that has no hold and no uncertain call, and whose dispatch
belongs to a stored tool call; every other dispatched intent stays
unclaimable, as before.

Like the guarded run itself, this function has no HTTP route. It is an
internal seam used by tests.

## Restart checkpoints: evidence

Run of record: database `p17e_final2`, all thirteen scenarios passed in
164.9 s. PIDs are the real panel PIDs of that run.
"Target ops" is the synthetic target's own counter for the scenario's path;
"model HTTP calls" is how often the mock model issued `fixture_http_get`.

| Checkpoint | Killed PID | State at SIGKILL | Restarted PID | Reconciliation | State after recovery |
| --- | --- | --- | --- | --- | --- |
| 1. Before approval (`plan.approval.before_request`) | 816670 | `http_get` received, `report_finding` absent, approvals `[]`, journal 0, receipt "", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 816732 | resume 1 accepted: http_get was received -> never_started | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#1:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| 2. Approval pending (`plan.approval.pending`) | 816973 | `http_get` received, `report_finding` absent, approvals `[#3:pending]`, journal 0, receipt "", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 816998 | resume 1 accepted: http_get was received -> never_started | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#3:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| 3. Approved, before execution (`plan.dispatch.admitted`) | 817232 | `http_get` executing, `report_finding` absent, approvals `[#5:allowed]`, journal 1, receipt "reserved", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 817290 | resume 1 accepted: http_get was executing -> never_started (receipt reserved) | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#5:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| 4. Side effect, not acknowledged (target holds its response) | 817578 | `http_get` executing, `report_finding` absent, approvals `[#7:allowed]`, journal 1, receipt "started", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 1 | 817725 | resume 1 refused: http_get was executing -> uncertain (receipt started); resume 2 refused: http_get was uncertain -> uncertain | task `created`, goal `open`, `http_get` uncertain, `report_finding` absent, approvals `[#7:allowed]`, receipt "started", sessions 0, findings 0, bindings 0, lineage false, hold true, blocks 1; **target ops 1**, model HTTP calls 1 |
| 5. Ingested, before binding (`plan.dispatch.returned`) | 817800 | `http_get` executing, `report_finding` absent, approvals `[#8:allowed]`, journal 1, receipt "completed", sessions 0, captures 1, findings 0, bindings 0, hold false; target ops 1 | 817996 | resume 1 accepted: http_get was executing -> confirmed_completed (receipt completed) (session restored from receipt) | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#8:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| 6. Finding and binding stored (`plan.tool.completed`) | 818120 | `http_get` completed, `report_finding` completed, approvals `[#10:allowed]`, journal 1, receipt "completed", sessions 1, captures 1, findings 1, bindings 1, hold false; target ops 1 | 818299 | resume 1 accepted: report_finding was completed -> confirmed_completed | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#10:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |

In every completed scenario the final state was: task `done`, goal `met`, one
approval (`allowed`, decided by `human`), one action-journal row, one runner
admission with receipt `completed`, one exclusive sealed capture session, one
complete capture, one finding, one evidence binding,
`chatgpt_plan_finding_lineage_complete` true, no hold, no recovery block,
target ops 1, model HTTP calls 1. The test then stored the finding as
`verified` through `SetFindingVerification`, which the 0037/0038 gate allows
only for complete lineage.

Per checkpoint:

1. **Before approval.** State at kill: call `received`, no approval row.
   After restart the reconciliation classed it `never_started`; the new
   process replayed the stored call, raised the approval, and nothing ran
   until the test approved it through the panel's HTTP route.
2. **Approval pending.** The restarted call attached to the original approval
   row (same id, still `pending`), observed through the pending fault point
   in the new process. The decision was sent to the new process and reached
   the original call. No second approval row exists.
3. **Approved, before execution.** Receipt `reserved` at kill. The new process
   started the same execution id; the admission row is unchanged; the call
   shows two entries and one dispatch.
4. **Side effect before acknowledgement.** The target held its response after
   counting the operation, and the panel was killed in that window. Receipt
   `started`. Recovery classed the call `uncertain`, kept the hold, and
   refused both the guarded resume (twice) and ordinary task control. After
   the target was released and three more seconds passed the counter was
   still 1, the model had not been asked again, and no finding existed. The
   runner refused a second start of that execution.
5. **Ingested before binding.** Killed after the runner returned and the
   capture was ingested, before the session row was stored. The new process
   rebuilt the session row from the receipt (worker id, proxy id, exclusive,
   sealed all equal to the receipt), did not run the request again, and the
   binding was then made once.
6. **Finding and binding stored.** The new process returned the recorded
   result of `fixture_report_finding` to the model without running it. One
   finding, one binding.

## Negative and concurrency results

Same run. All end with nothing executed that was not approved and nothing
executed twice.

| Scenario | Killed PID | State at SIGKILL | Restarted PID | Reconciliation | State after recovery |
| --- | --- | --- | --- | --- | --- |
| Finding written, tool result not stored (`plan.tool.executed`) | 818449 | `http_get` completed, `report_finding` executing, approvals `[#12:allowed]`, journal 1, receipt "completed", sessions 1, captures 1, findings 1, bindings 1, hold false; target ops 1 | 818611 | resume 1 refused: report_finding was executing -> uncertain | task `created`, goal `open`, `http_get` completed, `report_finding` uncertain, approvals `[#12:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold true, blocks 1; **target ops 1**, model HTTP calls 1 |
| Approval denied after restart | 818681 | `http_get` received, `report_finding` absent, approvals `[#14:pending]`, journal 0, receipt "", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 818742 | resume 1 accepted: http_get was received -> never_started | task `created`, goal `open`, `http_get` completed, `report_finding` absent, approvals `[#14:denied]`, receipt "", sessions 0, findings 0, bindings 0, lineage false, hold false, blocks 0; **target ops 0**, model HTTP calls 1 |
| Consent revoked while the panel was down | 818822 | `http_get` executing, `report_finding` absent, approvals `[#16:allowed]`, journal 1, receipt "reserved", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | see below | provider refused, claim refused | task `created`, goal `open`, `http_get` executing, `report_finding` absent, approvals `[#16:allowed]`, receipt "reserved", sessions 0, findings 0, bindings 0, lineage false, hold true, blocks 0; **target ops 0**, model HTTP calls 1 |
| Second panel started while the first owns the task | 818969 | `http_get` received, `report_finding` absent, approvals `[#17:pending]`, journal 0, receipt "", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 818994 | resume 1 accepted: http_get was received -> never_started | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#17:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| Killed twice while pending; decided with no panel running | 819248, 819304 | `http_get` received, `report_finding` absent, approvals `[#19:pending]`, journal 0, receipt "", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 819304, 819326 | resume 1 accepted: http_get was received -> never_started; resume 1 accepted: http_get was received -> never_started | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#19:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| Provider cut on every request after restart | 819691 | `http_get` completed, `report_finding` completed, approvals `[#21:allowed]`, journal 1, receipt "completed", sessions 1, captures 1, findings 1, bindings 1, hold false; target ops 1 | 819962 | resume 1 accepted: report_finding was completed -> confirmed_completed | task `created`, goal `open`, `http_get` completed, `report_finding` completed, approvals `[#21:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |
| Runner killed together with the panel | 820230 | `http_get` executing, `report_finding` absent, approvals `[#23:allowed]`, journal 1, receipt "reserved", sessions 0, captures 0, findings 0, bindings 0, hold false; target ops 0 | 820292 | resume 1 refused: http_get was executing -> unavailable; resume 2 accepted: http_get was executing -> never_started (receipt reserved) | task `done`, goal `met`, `http_get` completed, `report_finding` completed, approvals `[#23:allowed]`, receipt "completed", sessions 1, findings 1, bindings 1, lineage true, hold false, blocks 0; **target ops 1**, model HTTP calls 1 |

Details the table does not carry, from the same run:

- Consent revoked: restarted panel PID 818856. The provider was refused
  ("ChatGPT plan run is not authorized"), the guarded resume was refused with
  the same error, ordinary resume was refused, the reservation stayed
  `reserved` and the target was never reached.
- Second panel: PID 819016 started while PID 818994 owned the task. Provider,
  guarded resume and ordinary resume were each refused with "guarded Plan task
  is owned by another panel process". The owned task kept its pending
  approval, got no hold and no block, and then completed in PID 818994.
- Killed twice: PIDs 819248 and 819304 were killed while the approval was
  pending; the decision was written with no panel running; PID 819326
  completed the task. Three claim rows exist.
- Provider cut: five model requests of the restarted panel were cut. The
  conversation stopped, the intent ended `blocked`, and no further model
  request, approval, execution, finding or binding was made.
- Runner killed: runner PID 820222 was killed with the panel. The first resume
  was refused as `unavailable` (connection refused) and marked nothing; after
  a new runner process started on the same ledger the second resume found the
  receipt `reserved` and started the execution once.
- Denied: the original approval row was denied through the restarted panel;
  no journal row, admission or target operation exists.

Further tests:

| Test | Covers |
| --- | --- |
| `TestPlanTaskClaimIsExclusiveAndFollowsConsent` (`db`) | Twelve concurrent claims, exactly one wins; wrong actor, login session or run cannot claim; a dispatched intent is claimable only with a live owner, no hold and a stored call; the same call cannot be dispatched twice without a restart; another call cannot take over a dispatch; revocation ends claiming and hold release; claim rows are append-only |
| `TestPlanContinuationStoresOneOpenResponseAndReplaysResults` (`db`) | One open response per conversation; changed tool, arguments or intent refused; results recorded once; rows immutable; a repeated tool-use id in a later response is a different call |
| `TestPlanContinuationUncertainIsTerminalAndHolds` (`db`) | `uncertain` cannot be left; a held task stores no model response |
| `TestPlanCallApprovalBelongsToTheSuspendedCall` (`db`) | An approval is adopted only for the same call: not an earlier request, other arguments, tool, call, conversation or an inexact correlation; two matches are an error |
| `TestContinuation*` (`agent`) | Replay without a model request and with unchanged argument bytes; completed call answered from the record; released process can neither ask the model nor run tools; entered call of unknown outcome is held; refused calls are settled; cancelled bodies record nothing |
| `TestPlanExecutionClassificationFailsClosed` (`server`) | Thirteen receipt cases: stale digest, other execution, task or action, unknown or empty state, missing receipt, unreachable runner |
| Phase 17D provenance tests, unchanged | Cross-execution evidence, incomplete capture, forged attribution |

## Regression results

All runs used the disposable PostgreSQL container and fresh databases.

| Suite | Result |
| --- | --- |
| `TestPhase17ERestartCheckpoints`, 13 scenarios | Pass, 164.9 s (run of record); two earlier complete passes on other fresh databases |
| Full `./server` with PostgreSQL, run alone | Pass, 278.4 s (17D: 286.5 s) |
| All Go packages without PostgreSQL (`./server` excluded, run above) | Pass, 30 packages with tests |
| `./db` with PostgreSQL, including migration replay with 0039 | Pass, 231.8 s |
| `./agent`, `./intercept`, `./guard`, `./evidence`, `./traffic` with PostgreSQL | Pass (106.2 s, 28.8 s, 11.5 s, 17.2 s, 46.3 s) |
| `-race`: `./intercept`, `./sandbox`, `./traffic`, `./evidence`, `./chatgptplan` | Pass |
| `-race`: `./db` Plan, lineage, retest and continuation tests | Pass |
| `-race`: `./agent` continuation, Plan and capture tests | Pass |
| `-race`: `./server` Plan, guarded, queue, resume and verification tests, 3 iterations | Pass, 176.9 s |
| `./sandbox` against rootless Podman | Pass. 150 passed, 2 skipped, 123.1 s |
| Model-driven Podman tasks (`TestPhase16ModelDrivenPodmanHTTP`, `TestPhase17DModelDrivenLineagePodman`) | Pass |
| Panel container SIGKILL (`TestPhase17PanelProcessRecovery`), `cmd/artex` built from this tree, real runner container | Pass |
| Frontend, Node 22.23.3 | `tsc --noEmit` passed. Auth 40, provider compatibility 10, scope approval 11, task egress 5, traffic stream 7, reducers 156. No browser or visual check |
| `gofmt`, `go vet`, `git diff --check` | Clean for every file changed here |

The Phase 17D queue-admission fixture fix and the server-suite timing are
preserved. Migrations 0037 and 0038 are unchanged; 0039 is additive. One
test-only defect was found in these runs: the new `agent` continuation tests
initialised secrets with a key of their own and failed next to the package's
other tests; they now use the package's shared helper.

Not run: the restart harness under `-race` (see "Known limits"), Kubernetes
sandbox tests, any browser check, any live inference.

## Defects found and fixed while validating

- An intent whose action had been dispatched could never be claimed again
  (a Phase 17C guard), so checkpoints 3, 5 and 6 reconciled correctly and then
  stalled. `ClaimIntentToken` now admits such an intent under the conditions
  listed under "Resume". The other guards on dispatched intents are unchanged.
- The stored message column is JSONB, which reformats arguments. The replay
  now restores the original argument text from the call row, so digests taken
  after a restart equal those taken before it.
- A call refused by a hook or a denied approval never enters the tool body and
  would have been replayed forever. It is now settled when its result appears
  in the conversation.
- A second panel on the same database would have held and paused a task that
  was live in the first. Startup now skips tasks whose claim is held.
- A resume attempt after an earlier refused attempt in the same process left
  only the first outcome in the claim audit. Each attempt is now recorded.

## Known limits

- The killed panel process is the server package in a re-executed test binary,
  not `cmd/artex` (see above).
- The runner keeps a digest of a completed execution's output, not the output.
  After a restart at checkpoint 5 the model is told the action completed and
  that its output is unavailable; it works from the captured traffic.
- An uncertain action stays held. There is no operator retry, so such a task
  cannot continue. This is deliberate until a safe retry exists.
- When the provider fails after a restart, the conversation stops and its
  intent ends `blocked`. A dispatched intent in that state cannot be reopened.
  Nothing is repeated, but the task needs an operator path that does not exist.
- Only the planner and worker conversations are journaled. A sub-agent session
  that requests a tool inside a guarded task is not covered by a test here.
- The approval timeout restarts in the new process.
- A panel that started while another panel owned a guarded task refuses that
  task for its whole lifetime, even after the owner has gone. It must be
  restarted to take the task over.
- Guarded-task responses are buffered, so there is no token-by-token stream.
- `resumeGuardedPlanTask` and the guarded run have no HTTP route or UI.
- The restart harness is not run under `-race`: the child swaps the DNS
  resolver configuration after background loops start.

## What is still open

1. An authenticated, transactional operator retry for uncertain actions that
   creates a new linked attempt with fresh consent, scope and approval.
2. An operator-facing, authenticated route and UI for resume and for reading
   recovery blocks.
3. The same six checkpoints against the shipped `cmd/artex` binary, which
   needs a decision on how a hidden provider is reached in a deployed panel.
4. Any validation with real ChatGPT Plan inference. None was run, by
   instruction.

## Go / no-go

**GO** for durable suspended tool continuation and the six restart
checkpoints: implemented, and validated with real process kills.

**NO-GO** for enabling or exposing the ChatGPT Plan provider. It stays hidden
until the four open items above are closed.

## Reproduction

```
CGO_ENABLED=0 go build -o /path/artex-runner ./cmd/artex-runner
export ARTEX_PG_DSN=postgres://…/<fresh database>?sslmode=disable
export ARTEX_DNS_RESOLVERS=off ARTEX_PHASE16_E2E=1 ARTEX_PHASE17E=1
export ARTEX_SANDBOX_DOCKER_TEST=1 ARTEX_SANDBOX_TEST_SOCKET=/run/user/1000/podman/podman.sock
export ARTEX_SANDBOX_TEST_TARGET_IP=<isolated non-loopback address>
export ARTEX_PHASE17_RUNNER_BINARY=/path/artex-runner
go test ./server -run TestPhase17ERestartCheckpoints -count=1 -v -timeout 40m
```

The proxy image is expected as `artex-egress-proxy:phase17d`, as for 17D.

---

The remainder of this document is historical. Where it conflicts with the sections above, the sections above are current.

# Phase 17D: queue-admission investigation and execution-specific capture provenance

Continuation from `5007af5d` on `feature/chatgpt-plan-provider`.

## Decision

**NO-GO for exposing the ChatGPT Plan provider in the task selector. Phase 17 is
incomplete.** The provider remains hidden and no `web/` file changed.

What changed in this continuation:

- The intermittent `TestResumePlanningQueuedTaskKeepsAdmissionBarrier` failure is
  explained with evidence. It is a fixture ordering defect, not a production
  invariant violation.
- Execution-specific HTTP capture provenance is implemented. The 0037 gate is
  neither removed nor bypassed: migration 0038 narrows it so that a guarded Plan
  finding may be stored as `verified` only when a database verifier establishes
  every execution and evidence relationship for every binding of that finding.
  Anything else stays blocked exactly as before.

What remains open, and why the decision does not change: the six panel restart
checkpoints have not been exercised against a live suspended model/tool
continuation, and there is still no safe operator retry. See
"Remaining requirements".

No live OpenAI inference, production service, or non-synthetic target was used.
All model traffic came from in-process mock Responses servers.

## Part A: queue-admission race

**Symptom.** `TestResumePlanningQueuedTaskKeepsAdmissionBarrier` failed about one
run in three under `-race` with `status:running queued:false`: a task the test
had queued for "resume" was found running with its queue entry gone.

**Investigation.** `Server.reconcileConcurrency` was temporarily instrumented
with an environment-controlled delay and a stack dump at the point of promotion
(removed afterwards; `server/goals.go` is unchanged).

| Run | Result |
| --- | --- |
| Baseline, `-race -count=20` | 2 of 20 failed |
| 30 ms delay injected in reconcile, `-race -count=5` | 2 of 5 failed |
| Promoting goroutine in every failure | `created by server.New` (`server/server.go:391`), the startup reconciliation |

**Cause.** `Server.New` starts one asynchronous `reconcileConcurrency` pass, and
the scheduler repeats it every five seconds. With the concurrency limit *off*,
that pass is specified to promote every queued task. The fixture enqueued the
task while the limit was still off and only then relied on the barrier. When the
startup pass was scheduled late it promoted the task, as designed. With the limit
on from the start there is a second window: the same pass parks a running,
unqueued, non-ready task as a bootstrap entry, which changes how a later
promotion starts it.

**Conclusion.** Production admission behaved according to its contract in every
observed interleaving. No path was found where a queued task is promoted while a
limit is in force and a slot is unavailable. The defect was the fixture building
its precondition in several unsynchronised steps while a legitimate background
pass was running.

**Fix.** The fixture now builds the whole precondition (limit on, task running,
queue entry, engine paused) under the scheduler's own lock `concMu`, so
reconciliation sees either nothing or the complete state. No assertion was
changed, removed or relaxed and no timeout was touched.

**Evidence after the fix.** 105 `-race` runs passed: 15 each with injected
reconcile delays of 0, 5, 20, 30, 40, 60 and 200 ms.

## Part B: execution-specific capture design

### Why the previous association was not proof

Before this change a capture was attributed to a *task*: one proxy per task held
one ingest capability, and the runner answered "which task" for it. Two
executions of the same task shared the proxy, so which execution produced an
exchange could only be inferred from time or from the runner receipt. Neither is
proof, and neither is used now.

### Execution-exclusive proxy session

For every durable (guarded) execution the runner does the following while
holding the task's exclusive execution lock:

1. Revokes the task's current ingest capability and removes the task's proxy
   *and* worker containers. Processes left behind by an earlier command die with
   the worker.
2. Binds the next capability to the admitted execution id, then creates a fresh
   worker and a fresh proxy. The capability is generated by the runner, handed
   only to the proxy container and never to the worker.
3. Runs the command.
4. Seals the session: stops the proxy gracefully so in-flight capture deliveries
   finish, revokes the capability, clears the execution binding, removes the
   proxy.

Ordinary (non-durable) commands of the same task take the shared side of the
same lock, so they cannot run inside a session and are never attributed to one.

The runner's `/v1/capture/validate` now answers `{task_id, execution_id}` for a
presented capability. The panel's ingest takes identity from that answer alone.
Request headers and body fields from the sender are not consulted for identity.

The scoped egress proxy is unchanged as the only final dialer (`DialPinned`). No
listener, route, network or dialer was added. The only proxy change is a
graceful HTTP shutdown on termination.

### Persistence

| Store | What is recorded | Mutability |
| --- | --- | --- |
| Runner ledger (SQLite) | `capture_exclusive`, `capture_sealed` on the execution receipt | Written once at completion |
| Traffic index (SQLite) | `execution_id` on `scoped_exchange_owners` | `BEFORE UPDATE` trigger aborts every update |
| PostgreSQL `chatgpt_plan_execution_captures` | exchange → execution, task, intent, payload digest, completeness | No update; delete only by parent cascade |
| PostgreSQL `chatgpt_plan_execution_sessions` | execution → worker, proxy, exclusive, sealed | Same |
| PostgreSQL `chatgpt_plan_action_calls` | (task, intent) → tool-use id, input digest, approval | Same |

A capture row is accepted only while the execution is admitted for that task and
has no session row yet, so nothing can be attributed to an execution after it
was sealed. A redelivery must match the stored row exactly.

### Verifier

`chatgpt_plan_finding_lineage_complete(finding)` is true only if the finding has
at least one binding and **every** binding joins, in one query:

Task → consent identity → intent node → approved tool call (one human decision,
`allowed`, exact correlation, same tool name, tool-use id and input digest) →
action journal dispatch → runner admission → exclusive sealed session →
complete capture of the same task → bound exchange → finding in that task's
exploration, with no hold naming a different original task.

`reject_incomplete_plan_verification` (replaced in 0038, same conditions as 0037)
raises unless that function is true. A second trigger re-evaluates a verified
finding whenever its bindings change and returns it to `blocked` when the
lineage is no longer complete. Deleting a guarded task returns its verified
findings to `blocked` before the lineage cascades away.

Two further checks sit outside the database, because PostgreSQL cannot see the
traffic index: evidence preparation and `TrafficExists` refuse an exchange when
the traffic index and PostgreSQL disagree about its execution, digest, task or
completeness, and the server's finding verifier requires that agreement for
every binding of a guarded finding.

### Migration

`0038_chatgpt_plan_execution_lineage.sql` is new and additive. `0037` is
byte-identical to the committed file. Migration replay tests pass with 0038.

### Known limits

- Complete captures exist only for plaintext HTTP without request body or query
  string (the Phase 15 limits). Anything else is captured as incomplete and
  cannot verify a finding.
- The Kubernetes backend has no capture session; guarded findings there cannot
  be verified.
- A guarded execution gets a fresh worker. Files under `/workspace` persist;
  process and tmpfs state from an earlier execution do not.
- If the panel stops between starting an execution and recording its session,
  the session row is missing and the finding stays blocked. Rebuilding the row
  from the runner receipt after a panel restart is not wired in.
- The tool-call edge is written when the sandbox tool forwards its tool-use id
  and exactly one human approval matches. Otherwise the edge is absent and the
  lineage is incomplete.
- The verifier requires the capture to belong to the finding's task, not to the
  finding's own intent.
- Retest promotion still skips guarded findings.
- A database superuser can disable triggers; that is outside this model.

## Production changes

| Area | Files | Change |
| --- | --- | --- |
| Runner | `sandbox/docker.go`, `sandbox/types.go`, `sandbox/executions.go`, `sandbox/runner.go`, `sandbox/client.go` | `ExecCapture` exclusive session, per-task execution lock, `ValidateCaptureSession`, session flags persisted on the receipt, validate endpoint returns the execution |
| Egress proxy | `sandbox/proxy.go` | Graceful HTTP shutdown so capture deliveries drain. Dialing, scope and audit are untouched |
| Traffic index | `traffic/scoped.go`, `traffic/scoped_ingest.go`, `traffic/traffic.go` | `execution_id` on the owner row, immutable owner rows, ingest handler that takes identity from the runner and calls a lineage recorder |
| PostgreSQL | `db/migrations/0038_chatgpt_plan_execution_lineage.sql`, `db/chatgpt_plan_lineage.go`, `db/chatgpt_plan_provenance.go` | Three lineage tables, verifier function, narrowed gate, binding re-check, downgrade on guarded task deletion |
| Evidence | `evidence/store.go` | Cross-store consistency check at evidence preparation and in `TrafficExists` |
| Panel | `server/server.go`, `server/chatgpt_plan_execution.go`, `server/finding_verification.go`, `server/customtool.go`, `agent/sandbox.go` | Session ingest wiring, tool-use id forwarded to the dispatch, session recorded after the runner answers, verifier requires cross-store agreement |

API-key provider workflows use the task-shared proxy as before: their captures
carry no execution, no lineage row is expected for them, and the gate does not
apply to unguarded tasks. A runner without capture support runs durable
executions as before and reports no session.

Deployment note: the egress proxy image must be rebuilt from this tree
(`Dockerfile.egress-proxy`). An older proxy image still enforces scope, but may
drop captures at session end, which leaves findings blocked rather than
mis-attributed.

## Part C: provenance integrity tests

`TestExecutionCaptureLineagePodman` (`sandbox/execution_capture_podman_test.go`)
uses the built `cmd/artex-runner` process, rootless Podman worker and proxy
containers, the real Unix-socket ingest, the traffic index and PostgreSQL. Two
synthetic HTTP operations and their variants go to a local listener on the
isolated address. The model is absent; the steps the engine performs around an
action are issued through the same database functions.

| # | Requirement | What the test shows |
| --- | --- | --- |
| 1 | Two executions of one task produce distinguishable captures | Executions a1 and a2 each hold exactly one exchange, `/a1` and `/a2`, with different exchange ids, proxy ids and worker ids |
| 2 | Each capture links to its runner execution | Traffic index, PostgreSQL row and runner receipt agree on execution, proxy and worker; finding bound to a1's exchange verifies |
| 3 | An execution cannot claim another's exchange | a2 claiming a1's exchange is refused in PostgreSQL and in the traffic index; stored owner unchanged |
| 4 | Task B cannot claim Task A's exchange | Evidence binding from task B is refused; B verifies only its own |
| 5 | Forged execution identifiers are rejected | Random capability, execution id used as capability, identity headers, unknown execution id at start, and replay of a completed execution are all refused |
| 6 | Incomplete captures cannot verify | Query-bearing request is stored incomplete and refused as evidence; a finding with no binding stays blocked |
| 7 | Process interruption keeps lineage consistent | Runner SIGKILL mid-request and traffic index reopen: interrupted execution is `started`, unsealed, has no captures, cannot be replayed or given a session; completed lineage still agrees across all three stores |
| 8 | Concurrent captures are not mixed | Tasks A and B run three requests each at the same time; each execution holds only its own three. An ordinary command of task A issued during a session is served but carries no execution |
| 9 | Revocation and cancellation | Cancelled reservation never starts and produces no traffic; killing a task mid-request leaves no capture for that execution; revoked consent refuses the next guarded dispatch |

A process detached by a1 that tries to reach the target after a1 was sealed made
zero requests and gained no attribution.

`TestPhase17DModelDrivenLineagePodman` runs the whole chain through the engine
with a mock Responses server: planner intent, worker HTTP tool, human approval
through the interceptor, guarded dispatch, runner, capture, finding, binding,
`prove_goal`. Every lineage row is written by production code and the goal
closes. `TestPhase16ModelDrivenPodmanHTTP` is the same task with the tool-use id
withheld: the tool-call edge is absent, `prove_goal` is refused and direct
promotion is rejected.

PostgreSQL tests in `db/chatgpt_plan_lineage_test.go` remove or forge each edge
in turn (no tool-call edge; approval by rule, by model, or still pending; no
session; session not exclusive; session not sealed; approval altered or removed
afterwards) and cover reassignment, mutation, deletion and a later unbacked
binding. Unit tests cover the ledger flags, ingest identity and the evidence
consistency check.

## Regression results

All runs used the disposable PostgreSQL container and fresh databases.

| Suite | Result |
| --- | --- |
| Full `./server` with PostgreSQL, run alone | Pass. 886 passed, 44 skipped, 286.5 s (previous 304.0 s) |
| All Go packages without PostgreSQL | Pass, 31 packages |
| `./db` with PostgreSQL, including migration replay | Pass, 287.5 s |
| `./agent`, `./intercept`, `./evidence` with PostgreSQL | Pass (104.5 s, 32.8 s, 18.9 s) |
| `-race`: `./sandbox`, `./traffic`, `./evidence`, `./chatgptplan` | Pass |
| `-race`: `./db` Plan, lineage and retest tests | Pass |
| `-race`: `./server` Plan, queue, concurrency and verification tests, 3 iterations | Pass |
| `./sandbox` against rootless Podman | Pass. 103 passed, 2 Kubernetes tests skipped, 136.8 s |
| Runner SIGKILL (`TestExecutionRunnerProcessRecoveryPodman`) | Pass, three checkpoints |
| Panel SIGKILL (`TestPhase17PanelProcessRecovery`), real runner container | Pass |
| Model-driven Podman tasks (both variants) | Pass |
| Frontend, Node 22.23.3 | `tsc --noEmit` passed. Auth 40, provider compatibility 10, scope approval 11, task egress 5, traffic stream 7, reducers 156. No browser or visual check |
| `gofmt`, `go vet`, `git diff --check` | Clean for every file changed here |

Two defects were found and fixed during these runs, both before commit:

- Deleting a guarded task whose finding was verified was rejected by the gate,
  because the finding was still `verified` while its lineage cascaded away.
  0038 now returns such findings to `blocked` first.
- Evidence recording accepted an exchange that the traffic index attributed to
  an execution PostgreSQL had no row for. Preparation now refuses it.

Test-only: Podman tests that share one disposable database now share one
throwaway key directory, because the first `InitSecrets` seals a seeded row.

Reproduction: the Podman tests expect the proxy image as
`artex-egress-proxy:phase17d`, built from this tree with
`Dockerfile.egress-proxy`, plus the environment described under "Reproduction"
in the historical section below. `TestExecutionCaptureLineagePodman` also needs
`ARTEX_PG_DSN` and `ARTEX_PHASE17_RUNNER_BINARY`.

## Remaining requirements

The six panel restart checkpoints are still open. Each needs the actual panel
process terminated at that boundary inside a live mock-model task, with an
independent target counter, and then restarted:

| Checkpoint | Needed to pass |
| --- | --- |
| Before human approval | Suspended tool call is durable; after restart the same call awaits the same approval and nothing has run |
| Approval pending | The live waiter is restored rather than a seeded row; a decision after restart reaches the original call |
| Approved, before execution | Exactly one runner reservation exists; restart neither loses nor duplicates the action |
| HTTP effect before acknowledgement | Target counter is one; execution is reported uncertain; no automatic replay |
| Ingestion before binding | Capture rows exist; the session row is rebuilt from the runner receipt; binding then proceeds once |
| Finding and binding complete | Lineage is complete after restart and verification is unchanged |

Prerequisites that do not exist yet:

1. A durable suspended model/tool continuation, so a restarted panel can resume
   the exact call instead of holding the task.
2. An authenticated, transactional operator retry that creates a new linked
   attempt with fresh consent, scope and approval, preserving prior attempts.
3. Session reconstruction from the runner receipt after a panel restart.

## Go / no-go

**NO-GO.** Execution-specific capture provenance is in place and the gate opens
only for findings whose full lineage the verifier establishes. The provider
stays hidden until the six restart checkpoints pass and safe retry exists.

---

The remainder of this document is historical. Where it conflicts with the sections above, the sections above are current.

# Phase 17 continuation from 2f9657e2

## Decision and scope

**NO-GO for restricted local task-selector integration. Phase 17 is incomplete.**
The provider remains hidden. This checkout already contained `df09b2cd` and
`2f9657e2` after the requested base `2c7635f7`; both are preserved.

This continuation closes the previously documented acceptance of Plan finding
proof without execution lineage, and repairs server test isolation. It does not
claim six live panel restart checkpoints or safe operator retry. No live OpenAI
inference, production target, unrestricted tool, provider fallback, or selector
integration was enabled.

## Verification gate

Migration `0037_chatgpt_plan_verification_gate.sql` classifies guarded tasks from
immutable task identity, run authorization, or the original dispatch journal.
Its PostgreSQL trigger rejects every INSERT/UPDATE that would store a guarded
finding as `verified`, including direct SQL retest/import paths. Deleting the
OAuth account does not remove this gate. Ordinary provider findings retain their
existing verification behavior.

`chatgpt_plan_finding_holds` keeps the classification per finding, independent of
the task: findings outlive task deletion (`findings.task_id` is `ON DELETE SET
NULL`) while every row that classifies the task cascades away. A hold is written
when a guarded finding is inserted or updated, when a task identity is bound
(existing findings), when a finding is reassigned away from a guarded task, and
by a `BEFORE DELETE` trigger on `tasks` for any finding not yet held. Hold rows
reject UPDATE, and reject DELETE while their finding exists; they disappear only
through the cascade from a deleted finding. `FinishFindingRetest` skips the
`verified` promotion for a guarded or held finding, so a reproduced/fixed retest
still completes and keeps its own verdict instead of failing on the trigger.

Limits of this control: it is enforced inside PostgreSQL against application
writers. A database role that can drop triggers, truncate the hold table or
delete `chatgpt_plan_task_identity` rows directly is outside its threat model.
Migration 0037 was amended before its first commit; a disposable database that
applied the earlier uncommitted text must be recreated (checksum mismatch).

`FindingPlanProvenanceBlocked` feeds the report verifier and finding proof
checker. The latter now also requires the finding, node, task and caller's
exploration to agree. Unverified observations, reports and task-owned bindings
remain available for operator investigation; neither an operator assessment nor
a runner admission opens the gate. This is a conservative rejection policy,
**not a completed lineage verifier**. Historical findings are not rewritten by
this migration; evaluating their proof again is blocked if they are guarded.

The combined mock-model/Podman fixture retains approval, scoped HTTP execution,
authenticated capture, PostgreSQL binding, digest and duplicate-dispatch checks.
Its stronger expected outcome is now refusal of `prove_goal`, with that refusal
returned to the mock model and the goal left unmet. The former positive Phase 16
proof result is no longer an acceptable Phase 17 outcome.

## Restart and reconciliation blockers

The production executable still lacks an authenticated test-only admission seam
for a mock Plan task and a durable suspended model/tool continuation. A seeded
approval row is not a live suspended tool call. Safe resumption needs the exact
call, approval, consent/session identity and linked new attempt to be persisted
before dispatch. This continuation does not add a production bypass to simulate
these conditions.

| Requested panel checkpoint | Result / limitation |
| --- | --- |
| Before human approval | Live panel/model termination not validated. Recovery conservatively holds restored Plan tasks. |
| Approval pending | Actual panel seeded pending/denied/allowed recovery fixture exists; this is not live waiter recovery. |
| Approved, before execution | Runner reservation fencing is covered separately; combined live panel boundary missing. |
| HTTP effect before acknowledgement | Real runner SIGKILL fixture covers uncertainty and target operation count; live panel boundary missing. |
| Ingestion before binding | Ingestion replay and transactional binding covered separately; live panel SIGKILL missing. |
| Finding and binding complete | Combined fixture retains an unverified finding/binding; live panel SIGKILL missing. |

Existing operator review uses ARTEX authentication, current session checks and
original immutable task ownership. It displays task approvals, calls, journal
state, server-linked runner receipts and task evidence. The append-only assessment
records operator, session version, outcome, timestamp and justification; unique
(task, intent) insertion fences repeated/concurrent decisions. Outcomes distinguish
confirmed completed, confirmed not executed and uncertain **operator assertions**.
All remain blocked. There is no positive retry/release endpoint. A runner's
`not_executed` cancellation can fence an unstarted reservation but does not restore
a lost tool continuation. Safe retry still needs a new linked attempt with fresh
consent, scope and approval checks. No automatic replay is introduced.

## Provenance inventory and precise missing edges

Migration 0036 preserves task → original ARTEX actor → consent UUID → account,
profile and model (without credentials), and intent/journal → runner execution
UUID plus normalized request digest. The runner's private durable SQLite ledger
preserves admission state, worker/proxy/backend IDs and response digest. The
traffic index preserves authenticated task ownership and immutable exchange
payload digest; PostgreSQL evidence snapshots/bindings retain request/response
body hashes and task ownership.

Missing: immutable exact model-call/approval → journal edge; execution-exclusive
proxy/capture identity; exchange → execution edge; a transactionally verified
complete chain to each finding/binding. A shared task proxy can carry concurrent
or background traffic after a command returns. Matching timestamps, task IDs,
commands or a completed runner receipt cannot safely fill these edges. A full
lineage schema and verifier are still required before opening the new gate.
Task B cannot prove Task A's finding through the database proof checker; existing
scoped evidence protections also continue to reject cross-task binding.

No exactly-once external execution claim is made. Database idempotency and a
runner admission fence do not resolve a lost acknowledgement of an external
side effect.

## Current validation results

Run on 2026-12-10 against this working tree (base `2f9657e2`) with a disposable
PostgreSQL 16 container, fresh database prefixes, mock Responses, synthetic
credentials, rootless Podman and the isolated synthetic target `192.168.122.1`.
No live inference and no production target. The earlier continuation was
interrupted before its regressions finished; nothing below is carried over from
that interrupted run.

| Check | Result |
| --- | --- |
| Full PostgreSQL server suite, original 12-minute deadline, run alone | **Passed in 304.038s**: 886 top-level tests passed, 43 existing opt-in/platform skips, 0 failed. |
| All 36 Go source-package paths, PostgreSQL unset | Passed (31 packages with tests; database tests skip). Server 52.146s, traffic 72.521s. `go test ./...` still cannot traverse `data/exec-home`. |
| Full PostgreSQL db / agent / evidence / intercept | Passed: 219.363s / 98.875s / 5.800s / 31.313s. Includes migration upgrade/replay coverage and the existing API-key provider and retest regressions. |
| Provenance gate tests (`db`, PostgreSQL, also under `-race`) | Passed: `TestPlanIncompleteProvenanceCannotVerify`, `TestPlanBindingHoldsExistingFindings`, `TestPlanLateGuardHoldsFindingsOnDeleteAndReassign`. |
| Migration 0037 | Applied on fresh databases by every PostgreSQL run above; replayed by hand on a migrated database without error; all four gate triggers present; zero guarded findings without a hold afterwards. |
| Focused race, PostgreSQL: db / agent (`Plan\|Phase1[67]\|Provenance\|Retest\|Verif\|ScopeDrift\|SandboxRunInfo\|Recovery\|Reconcil`) | Passed: 21.028s / 35.402s. |
| Focused race, PostgreSQL: server, same filter | **1 failure in 3 runs.** `TestResumePlanningQueuedTaskKeepsAdmissionBarrier` failed once (`task_resume_planning_test.go:121`: got `status:running queued:false`, want queued) while the db and agent race packages ran in parallel. Two reruns of the same filter passed (64.714s, 69.219s), as did five isolated `-race` runs and the full non-race suite. The test (ordinary queue admission, no Plan code, not touched by this change) is recorded as an unresolved intermittent; no timeout or assertion was changed. |
| Full race: enrich / sandbox / traffic / evidence / chatgptplan | Passed: 4.811s / 16.712s / 396.161s / 6.720s / 4.301s. |
| Rootless Podman containment, detached-child termination, exit-124, scoped capture + PostgreSQL | Passed, 57.623s for the sandbox package run including the runner fixture below. |
| Actual runner process SIGKILL (`TestExecutionRunnerProcessRecoveryPodman`) | Passed, 12.99s: reserved (0 target operations), side effect before acknowledgement (1), completed (1); replay refused in each. Three runner boundaries, not six panel checkpoints. |
| Actual panel process SIGKILL (`TestPhase17PanelProcessRecovery`) | Passed, 9.01s: rebuilt `cmd/artex`, exit 137, new PID, pending/denied/allowed decisions and recovery holds preserved. Seeded persisted state, not a live suspended tool call. |
| Combined mock-model / Podman / PostgreSQL task (`TestPhase16ModelDrivenPodmanHTTP`) | Passed, 14.37s, with the new expected outcome: one target operation, finding and binding stored unverified, `prove_goal` refused with the provenance reason returned to the mock model, goal not met, direct promotion rejected. |
| Frontend (Node 22.23.3) | `tsc --noEmit` passed. Auth 40, provider compatibility 10, scope approval 11, task egress 5, traffic stream 7, reducers 156 passed. No browser interaction or visual QA. |
| API-key provider compatibility | Covered by the all-package, PostgreSQL and frontend runs above; ordinary-provider verification and retest promotion are asserted unchanged. No provider routing or selector change; no `web/` file is modified. |
| `gofmt`, `go vet ./db ./server`, `git diff --check` | Clean. |
| Helm rendering, Kubernetes durability, Compose parse | Not rerun in this continuation. |

### Server-suite timeout root cause

The 12-minute overrun was cumulative fixture work. Eleven ordinary task rows
leaked into the package database: ten from
`TestSandboxScopeDriftBlockedAcrossProxyWebFetchAndBrowser` and one from
`TestTaskSandboxRunInfoIncludesCompanyScope`. Every later `Server.New` restored
them and ran fail-closed recovery plus a local-process scan per task. The fix is
in tests only: both fixtures now delete their tasks; operator-review, Phase 16
recovery and Podman fixtures restore the process-wide sandbox executor they
install; the scripted worker fixture cancels its run context on cleanup.
Production recovery, process cleanup and timeouts are unchanged. The suite now
completes in about 304s on this host (301.9s in the interrupted run, 304.0s
here), with the same 886 passing tests previously reached only by splitting it.

### Corrections made while finishing this continuation

- Hold rows could be removed with a direct DELETE; they are now deletable only
  through the cascade from their finding.
- A finding stored before its task became guarded through a classifier without
  its own trigger (or concurrently with the identity row) had no hold, so task
  deletion would have released it. Task deletion and reassignment now write it.
- A reproduced/fixed retest of a guarded finding failed the whole
  `FinishFindingRetest` transaction on the trigger, leaving the retest
  unfinished. Promotion is now skipped and the retest completes.

## Implemented controls versus open requirements

Implemented and validated here: fail-closed verification gate at the database,
report verifier and proof checker; per-finding holds that survive task and
account deletion; cross-task proof rejection; test isolation repairs.

Still open, each blocking: (1) all six live panel OS-process restart
checkpoints; (2) safe action retry and operator reconciliation across recovery;
(3) complete execution-specific provenance from runner action to recorded HTTP
exchange. The gate refuses verification because (3) is missing; it does not
supply it. **Decision: NO-GO. The ChatGPT Plan provider stays out of the general
task selector.**

---

# Historical validation at 2f9657e2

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
