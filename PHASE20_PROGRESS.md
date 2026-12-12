# Phase 20 progress

Branch `feature/chatgpt-plan-provider`. The plan for the phase is in
`PHASE19_CLOSEOUT.md`, section 8. This document records what was built, step
by step. No live model request was sent for anything below; every test uses
the mock.

## 20A. Truthful completion semantics

### The problem

`Planner.Plan` returned one boolean, `met`. The engine had one branch for it:
log `judged all goals met`, set the task `done`, cancel the workers with the
cause `goal_met`. Phase 19's host-side finish for the pilot went through the
same boolean, so a task whose bounded workflow had merely ended was recorded
with the status, the log line and the cancel cause of a verified completion
(live task 6: `done`, goal still open).

### Architecture changes

| Where | Change |
| --- | --- |
| `agent/planner_progress.go` | `Plan` returns a `PlanOutcome` instead of a boolean: `continue`, `goals_verified`, `workflow_complete`. `verifiedOutcome` re-reads the goal nodes before reporting `goals_verified`; an open goal, or goal records that cannot be read, gives `continue` with an error. The host hook (`SetEmptyRoundFinal`) now yields `workflow_complete`; it no longer emits an activity itself. |
| `agent/cancelcause.go` | New cause `workflow_complete` ("The bounded workflow finished … No goal was verified"). `goal_met` is used only for verified completion. |
| `db/coverage_ledger.go`, `db/tasks.go` | `EndReasonWorkflowComplete = "workflow_complete"`. `tasks.end_reason` (an existing free-text column) is read with every task (`Task.EndReason`). **No migration**: the column exists and has no constraint. |
| `server/engine.go` | The planner loop switches on the outcome. `goals_verified` keeps the previous branch unchanged. `workflow_complete` calls `completeWorkflow`: guarded status write `done` with `end_reason=workflow_complete`, one log line (`workflow completed; security goal remains unverified`), one activity line with the same words, cancel with the new cause. It closes no goal and creates no finding. |
| `server/engine_timeout.go` | The final judgment of a timed-out or budget-ended task counts only `goals_verified` as met, as before. |
| `server/manager.go` | The live task handle mirrors the end reason: set by the guarded terminal write, cleared when the task runs again, loaded at start. |
| `server/dto.go`, `server/server.go` | The task API returns `end_reason` and a derived `completion`: `goals_verified`, `workflow_complete`, `held` or nothing (`taskCompletion`). |
| `db/chatgpt_plan_retry.go` | `ChatGPTPlanHeldTasks`: the held guarded tasks, for the task list. |
| `server/chatgpt_plan_pilot.go` | The pilot's finish reason is now only the host-record sentence; the engine adds the fixed prefix. |
| `web/src/lib/status.ts`, task list, task page, dashboard | Three task states beside the plain ones (below). |

### Completion-state semantics

| Outcome | Decided by | Stored | Shown as |
| --- | --- | --- | --- |
| `goals_verified` | Every goal node is `met`. A goal becomes `met` only through `prove_goal` (a finding must pass the server-side traffic proof check) or is refused by `goal_met` while any goal is open; `Plan` reads the goal nodes again before reporting it. | `status=done`, `end_reason=''` (unchanged) | "Completed · goals verified", green, only when the task has goals and all are met |
| `workflow_complete` | A host hook, from host records. Today only the pilot: GET claimed, dispatched, completed without error, originating intent done, nothing ready or running. | `status=done`, `end_reason=workflow_complete` | "Workflow completed · goal unverified", amber, with a sentence saying nothing was verified |
| `continue` | Everything else, including a model that writes that the goal is met. | no change | the running, paused or planning state as before |
| held | A guarded task with a recovery hold and no terminal status. | hold record (unchanged) | "Held · needs operator", red |

What the model writes is never an input to any of these. `prove_goal` and its
evidence gate remain the only way a goal is closed.

A `done` task with no end reason and an open goal (the historical live task
6, and any goalless task) gets no completion label: it reads "Completed" with
its goal count beside it, as before. Historical rows were not rewritten.

### Durability and idempotency

`completeWorkflow` writes through `SetTerminalStatusGuarded`, one statement
that changes a task only if it has no terminal status yet. Of any number of
callers (a second planner round, a replay after a restart, another process)
exactly one records the completion and its activity line; the others change
nothing, including the completion time. A verified completion that is already
stored is not relabelled by a later workflow completion, and the other way
round. The end reason is cleared when the task runs again.

### Compatibility

- `Planner.Plan` changed its first return value from `bool` to `PlanOutcome`.
  Both callers and the tests were updated; code outside this repository that
  calls it has to compare with `agent.PlanGoalsVerified`.
- The task API gained two optional fields. Old clients ignore them; the new UI
  falls back to the plain status when they are absent or unknown.
- The wording of the pilot's completion activity changed (worker `system`,
  fixed prefix). The four live runs' stored records are untouched; task 6
  keeps its old wording and empty end reason.
- No schema change. No change to `prove_goal`, findings, approvals, sandbox
  dispatch, scope or the provider.
- Verified completion is unchanged in status, log line, cancel cause and
  stored fields.

### Tests

All with mock inference. Scenario to test:

| Scenario | Test |
| --- | --- |
| Workflow completed with an open goal | `server` `TestPhase20AWorkflowCompletionIsDurableAndIdempotent`; `TestPhase19PilotFinishesAfterTheResultPodman` (real engine, runner, Podman sandbox, mock route); `agent` `TestPlanOutcomeWorkflowCompleteProvesNothing` |
| Genuine verified-goal completion | `server` `TestPhase20AVerifiedCompletionKeepsItsMeaning`; `agent` `TestVerifiedOutcomeNeedsTheGoalRecords` and the existing proof-gate tests (`p43` bench: a bound finding closes the goal, an unbound one is refused) |
| Planner claims success without host evidence | `agent` `TestPlanOutcomeIgnoresAModelClaimOfSuccess`; `server` `TestPhase20APilotFinishNeedsHostRecords` (nothing delivered) |
| Approved tool call never dispatched | `db` `TestPlanPilotGETDeliveredStateMatrix`; `server` `TestPhase20APilotFinishNeedsHostRecords` |
| Tool call still executing | same two |
| Tool call failed, or outcome uncertain | `db` matrix |
| Intent still running, reopened or blocked | `db` matrix; `server` test |
| Additional work ready, then running | `server` `TestPhase20APilotFinishNeedsHostRecords` |
| Concurrent completion attempts | `db` `TestWorkflowCompleteEndReasonIsStoredOnce` (20 writers); `server` durable test (20 engine calls) |
| Restart or replay of a completed task | both of the above: replays change nothing; the stored row reloads with its end reason |
| States shown | `server` `TestTaskCompletionStates` (12 cases); `web` `test:task-completion` |
| Cancel cause | `agent` `TestPlanOutcomeNames`; `server` `TestPhase20AWorkflowCancelCause` |

### Runs

2026-12-12, working tree on top of `9086d1d2`, a fresh database per run,
rootless Podman, shipped binaries built from the same tree.

| Run | Result |
| --- | --- |
| `go vet` (`chatgptplan`, `server`, `agent`, `db`, `sandbox`); `gofmt` on changed files | pass |
| `go test -race ./chatgptplan` | ok |
| `go test ./agent` | ok (140 s) |
| `go test -race ./agent`, outcome, planner-progress, cause and proof-gate tests | ok |
| `go test ./db` | ok (402 s) |
| `go test -race ./db`, plan, pilot, completion and status tests | ok |
| `go test ./sandbox` with the Podman variables | 106 pass, 0 fail, 2 skip (Kubernetes) |
| `go test -race ./server`, Phase 19 and 20A selection, Podman | 22 pass, 0 fail, no race report |
| `go test ./server` (full), Podman variables, shipped binaries | 929 pass, **1 fail**, 43 skip |
| Frontend: all 22 `test:*` scripts (including the new `test:task-completion` and `test:i18n`) | pass |
| Frontend: `tsc --noEmit`; `biome check` on the changed files (errors only); `build:static` | pass |
| Containers before and after the regression | identical; `pilot19c-task6-worker` kept |

The one failure is `TestTaskArchiveSandboxDocker` (both subtests: `sandbox
runner cannot reach docker`). It is not caused by this change: it fails the
same way on the unchanged commit `9086d1d2` (checked in a separate worktree).
The test needs a Docker daemon on the default socket; this machine has only
rootless Podman. It did not appear in earlier regressions because it is
gated by `ARTEX_SANDBOX_DOCKER_TEST`, which this run set for the server
package for the first time. Earlier runs counted it among the skips.

Not run: the full server and agent suites under the race detector (the
selections above were), Kubernetes tests, a browser check of the pages.

### Test containers

The Phase 19 loss had one cause: the runner names a task's container
`artex-worker-<task id>` and replaces a container of that name, and a test in
a fresh database reuses small task ids. The kept container of live task 6
was renamed to `pilot19c-task6-worker` (its inspect output and logs were
already in the evidence directory), and the regression script now refuses to
start if any `artex-worker-<n>` or `artex-egress-<n>` container exists, and
compares the container list before and after. The naming itself is unchanged;
a test-only name prefix is listed under 20H.

### Remaining risks

- `goals_verified` is as strong as the goal records. `goal_met` on a task
  without goal nodes still ends it on the model's word (existing behaviour,
  kept); such a task is shown as plain "Completed", never as verified.
- The UI label depends on `goals_total` and `goals_met` from the metrics
  query. If that query fails the task reads "Completed" without a label; it
  never reads as verified by mistake.
- Only the pilot has a host hook. Any later bounded workflow needs its own
  host-record check; nothing generic decides "the workflow is over".
- The new labels were checked by unit tests, the type check and a production
  build, not by looking at the pages in a browser.
- Translations of the six new strings (fr, pt-BR, tr, vi, zh-CN) were written
  without a native review.
- Live: not exercised. The next live run will be the first to store
  `end_reason=workflow_complete`.

### Readiness for 20B

**GO for starting 20B**, with these notes.

- The three outcomes exist and are stored, logged, cancelled and shown
  differently; verified completion is unchanged; completion is recorded once.
  20B (rebinding a live provider after a restart, live resume and retry) will
  report through this without further change.
- 20B must keep one rule this step relies on: a restarted or resumed task
  that is already `done` is not run again, and a replayed completion is a
  no-op. The tests here cover the replay at the status write; 20B's restart
  harness should cover it with the production provider on a mock transport.
- Before any regression in 20B: no container may sit in the
  `artex-worker-<n>` name range (the script checks this).
- `TestTaskArchiveSandboxDocker` should either take the Podman socket from
  `ARTEX_SANDBOX_TEST_SOCKET` like the other sandbox tests or stay out of
  the Podman regression. It is unrelated to the plan work and was left as it
  is.
- The first live `workflow_complete` will be stored by the next supervised
  run, which needs the owner's authorization as before.

---

## 20B. Durable live execution

Started on the owner's "go ahead with Phase 20B". Mock transport only: no
live model request, no new pilot task, no real target, selector off. The
supervised live run with a planned restart is **not** done and needs the
owner's separate authorization.

### The problem

Through Phase 19 a live task belonged to one panel process. Its production
provider existed only in that process's memory, the operator routes refused
every decision in pilot mode, and a process prepared exactly one task. A
restart at any point ended the task as held with nothing an operator could
do about it. Tasks 1, 4 and 5 are in that state today.

### What changed

| Area | Change |
|---|---|
| Rebinding | The owner's resume decision (`POST /api/chatgpt-plan/tasks/{id}/recovery/resume`) rebinds the production provider in pilot mode, with `bindPlanPilot`: the same checks as at the start (owner, login session, password version, unrevoked and unexpired consent, account, scopes, credential policy), the provider wrapped in the task's continuation journal and request budget. Nothing is bound at startup, by a timer, or for a task another live process owns. |
| Confirmation | A live resume needs the task's phrase (`send live model requests for task <id>`) in `confirm`, besides the decision and its justification. Without it: 400, nothing bound. The recovery view carries the phrase (`live_resume_confirmation`); the recovery page makes the operator type it and never fills it in. |
| What stays refused | Retry and budget extension of a live task (409). The single GET claim is never released, and a live budget is never extended. A task whose budget is used up is not resumable (the view says why). A finished task is not resumable or startable. |
| Tasks per process | The in-memory "one task per process" state is gone. The rule is now read from the database: one live task per account **in flight** (started, not finished, not held); a second task cannot be prepared while one is prepared-and-startable or in flight. A process can run a second task after the first ends. |
| Start after a restart | A task that was prepared and never started (no claim, no model request) can still be started once after a restart. The start then goes through the same reconciliation as a resume and releases the startup hold. |
| Two live panels | The process that prepares a task holds a per-task preparation mark (a PostgreSQL session advisory lock, released at the start, at shutdown, or when the process dies). Another panel process refuses to start the task while the mark is held (409). The first full regression found this: without the mark a second running panel started a task the first had prepared. |
| Pending approval | An approval request of a suspended guarded call now stays **pending** across an orderly panel shutdown. Before, the shutdown denied it as "work cancelled" (a kill left it pending). The decision remains a person's; the restart decides nothing. Only a guarded Plan call interrupted by a process shutdown is treated this way; any other cancelled wait is denied as before. |
| Transcript | An orderly shutdown also made the agent loop write an answer for the suspended call into the worker's transcript ("approval not granted", "tool execution interrupted"). Restored as written, the model was told its call was refused and the suspended call never continued. `reconcileTranscript` now drops such an answer before the conversation is restored when the journal does not back it: the call was entered and has no recorded result, or it was never entered and its approval request is undecided or was allowed by a person. A refusal by a person or a rule keeps its answer. Dropped records are appended to `<session>.suspended.jsonl` beside the transcript. |
| Budget across a restart | The engine wakes the planner once when a task resumes. For the pilot that round had nothing to decide and cost one of five requests, so a restarted task could not finish. `Planner.SetRoundWithheld` lets the host withhold a round; the pilot withholds it while its intent is waiting or being worked. A restart with a pending approval now costs no model request. |

No schema migration. No change to the endpoint, the tool set, the GET claim,
the budget ceiling (5) or the selector.

The shutdown and transcript changes are not pilot-specific: they apply to
every guarded Plan task (validation mode as well). They are the part of this
step most worth a second look.

### What a restart does now

| State at the restart | After the restart | Operator action | Result |
|---|---|---|---|
| Prepared, never started | Held, nothing sent | Start with the phrase | Runs as a first start |
| GET waiting for approval | Held; approval still pending; nothing sent or run | Resume with the phrase, then approve (either order) | GET runs once; task completes `workflow_complete` in 5 requests |
| GET done, result stored, model request in flight | Held; the lost request counts against the budget | Resume with the phrase | Worker reports the stored result; GET not repeated; no second approval; ends held on budget (5 of 5) |
| Held on a model error | Held; nothing retried | Resume with the phrase (renew consent first if it expired) | Continues; the failed request counts, so the task ends held on budget after the GET |
| Held on budget | Held | None: resume, retry and extension are refused | Stays held |
| Done | Done, not held | None: start and resume are refused | Not run again; a replayed completion is a no-op; one completion note |

A failed or lost model request still means a budget-5 task cannot finish:
the fifth request is spent before the planner's last round. That is the
truthful outcome under the current ceiling, not a defect of the resume.

### Files

- `server/chatgpt_plan_pilot.go`: account rule (`planPilotAccountBusy`),
  start after restart, `planPilotResumeBlocked`, `planPilotRoundWithheld`.
- `server/chatgpt_plan_operator.go`: live resume with phrase and rebind;
  recovery view (`live_resume_confirmation`, pilot reasons).
- `db/chatgpt_plan_pilot.go`: `ChatGPTPlanPilotAccount`,
  `ChatGPTPlanPilotTasksInFlight`, `ChatGPTPlanPilotTasksPrepared`.
- `db/chatgpt_plan_continuation.go`: `ChatGPTPlanCallApprovalUnrefused`.
- `intercept/intercept.go`: `settleCancelled`; `agent/cancelcause.go`:
  `ProcessShutdown`.
- `agent/continuation_transcript.go` (new), `agent/worker.go`.
- `agent/planner.go`, `agent/planner_progress.go`: `SetRoundWithheld`.
- `web/src/lib/plan-recovery.ts`, the reconciliation page.
- Tests: `server/phase20b_durable_test.go` (new),
  `agent/continuation_transcript_test.go` (new),
  `intercept/shutdown_pending_test.go` (new), additions to
  `agent/planner_outcome_test.go`, `web/src/lib/plan-recovery.test.mjs`;
  `server/phase19_pilot_test.go` gained `boot`/`restart`; two Phase 19
  assertions that said "a pilot never offers resume" were updated.

### Tests

The restart harness stops the panel the way `cmd/artex` does (cancel with
`AbortShutdown`, drain), closes the manager, and starts a new manager, engine
and server on the same database and data directory, with the production
provider on the mock transport. Runner, sandbox and mock endpoints keep
running.

| Test | Proves |
|---|---|
| `TestPhase20BRestartWhileApprovalIsPendingPodman` | Restart decides and runs nothing; approval stays pending; resume without or with a wrong phrase is 400; confirmed resume rebinds; the original approval request is reused; GET once; `done` + `workflow_complete` in exactly 5 requests; then: second start 409, resume 409, replayed completion no-op, second restart leaves it done and unheld with one completion note |
| `TestPhase20BApprovalDecidedBeforeResumePodman` | An approval given while the task is held runs nothing; after the resume the GET runs once on that decision with no second request |
| `TestPhase20BRestartAfterTheGETPodman` | Stored result is reported, GET and approval not repeated, ≤5 requests, then held on budget; resume and extension refused |
| `TestPhase20BHeldOnModelErrorResumesOnlyByDecisionPodman` | No retry by the hold or the restart; expired consent blocks the resume (409); renewal then resume works; GET once; ends held on budget |
| `TestPhase20BPreparedTaskStartsAfterRestartAndAccountRulePodman` | Second prepare refused while one is prepared or in flight; start after restart; a second task of the same account runs in the same process afterwards |
| `TestReconcileTranscriptDropsOnlyUnbackedAnswers` | The four cases of the transcript rule; dropped records kept; file mode kept |
| `TestCancelledAskStaysPendingOnlyForASuspendedPlanCall` | Cancel denies; shutdown of an ordinary call denies; shutdown of a suspended Plan call stays pending and decidable |
| `TestPlanRoundWithheldAsksNoModel` | A withheld round asks no model and concludes nothing |
| `plan-recovery.test.mjs` | The phrase must be typed exactly |

Each of the three engine fixes was seen failing first: with the request
denied at shutdown the resumed task never asked for approval again; with the
transcript restored as written the model was told "approval not granted" and
the GET never ran; with the planner round not withheld the task ended held
at 5 of 5.

### Not covered

- **Kill, not orderly stop.** The harness stops the panel in order. A kill
  at each checkpoint of a tool call is covered by the Phase 17E
  child-process harness, which runs the loopback provider, not the
  production provider. The two paths now converge on the same state (pending
  approval, conversation ending at the model's call), but a kill of a live
  pilot panel is not tested end to end.
- **Two panel processes.** A task has one owner (the task claim) and one
  preparer (the preparation mark). The per-account rule, however, is
  serialized in one process and read from the database: two panels on one
  database could each start a different task of the same account at the same
  moment. The mark is also lost if its database connection drops while the
  panel keeps running.
- **Token refresh across a restart**, and consent bound to a login session
  that changed (password change): covered by earlier unit tests of the token
  source, not by the restart tests.
- **Live.** Nothing here was run against OpenAI.

### Runs

Final tree, 2026-12-12, guarded script
`~/artex-pilot-19c/investigation/regress-20b/run.sh` (aborts if a container
sits in the `artex-worker-<n>` range; fresh database per suite, dropped
afterwards).

| Suite | Result |
|---|---|
| `go vet` chatgptplan, server, agent, db, sandbox, intercept, guard | pass |
| chatgptplan, race | pass |
| agent, full | pass |
| agent, race (outcome, continuation, transcript, withheld round) | pass |
| intercept + guard, race | pass |
| db, full | pass |
| db, race (plan, pilot, status) | pass |
| sandbox, Podman | 106 top-level pass (153 with subtests), 0 fail, 2 Kubernetes skips |
| server, race: Phase 19, 20A, 20B and pilot selection | 27 top-level pass (29 with subtests), 0 fail, no race reported |
| server, full, Podman | 934 top-level pass, 1 fail, 43 skip. The failure is `TestTaskArchiveSandboxDocker`, as in 20A: it needs a real Docker daemon and fails the same way on `9086d1d2` |
| Containers before and after | identical |
| Frontend: all 22 `test:*` scripts, `tsc --noEmit`, `build:static` | pass |

The first full run of this step failed two Phase 19 tests. One was an
assertion that a pilot is never resumable. The other was the two-panel gap
described above, fixed with the preparation mark before the final run.

Not run: the full server and agent suites under the race detector,
Kubernetes, a browser check of the recovery page. Biome reports formatting
differences in the three touched frontend files; the same four reports exist
without this change.

### Readiness for the supervised live restart run

**GO to ask the owner for it; it is not started.** On the mock transport the
whole path works with the production provider: restart with the approval
pending, confirmed resume, human approval, one GET, `done` with
`end_reason=workflow_complete`, five requests.

What the live run would add, and what it needs:

- It would be the first live `workflow_complete` and the first live rebind.
- Budget 5 has no slack. Any failed or lost request ends the task held on
  budget, by design. The restart should therefore be made while the GET
  waits for approval, which costs no request.
- The panel must be stopped with SIGTERM, not killed: the kill path of a
  live panel is not tested end to end.
- New binaries must be built from this commit; the ones in
  `~/artex-pilot-19c/bin` are from `719b8e3b`.
- Tasks 1, 4, 5 and 6 are not touched by it. Tasks 1, 4 and 5 are held; 4
  and 5 have used their budgets and stay unresumable, task 1 has budget
  left, so a panel built from this commit may offer a resume for it (not
  checked against the pilot database). Resuming it would be a new live
  decision and is not part of this.
- Owner actions: authorize the run; type the start phrase; type the resume
  phrase after the restart; approve the GET.

After that run: 20C (failure conformance and limits) per
`PHASE19_CLOSEOUT.md`.

### The supervised live restart run (task 7, 2026-12-12)

Authorized by the owner ("go ahead with the live restart run"). Binaries
built from `3c5d68d9`. Pilot database `artex_pilot19c`, synthetic target
`http://192.168.122.1:18080/proof`, budget 5, selector off.

| Time | Step | Result |
|---|---|---|
| 19:26:23 | Task 7 prepared | 201; no request sent. A second prepare was refused (409, "prepared and not started") |
| 19:26:37 | Start | 409: the stored access token had expired, and the task claim requires an unexpired one |
| 19:29:04 | Account refreshed through the panel's `accounts/{id}/refresh` route | 200; no model request |
| 19:29:16 | Start with the phrase | Requests 1–3 accepted (planner 2, worker 1); approval #8 for the GET pending; target log empty |
| 19:29:36 | Panel stopped with SIGTERM | Exit in 1 s; "leaving the claim running"; approval #8 still pending; 3 requests; target log empty |
| 19:29:43 | Panel started | Task held, shown as `held`; resume offered with the phrase; nothing sent |
| 19:30 | Resume without the phrase | 400 |
| 19:30:08 | Resume with the phrase | 200, "1 suspended tool call(s) reconciled"; provider bound again; the worker waits on the **same** approval #8; planner round withheld; still 3 requests; `exp7-worker-i20.suspended.jsonl` written |
| 19:30:54 | Owner allowed approval #8 in the panel | GET claimed |
| 19:31:00 | GET | One line in the target log, 200 |
| 19:31:01–05 | Requests 4 (worker) and 5 (planner) | Accepted |
| 19:31:09 | Completion | `done`, `end_reason=workflow_complete`, "workflow completed; security goal remains unverified" |

Final records: 5 model requests of 5, none failed; one admission, one
dispatch, one completed `fixture_http_get`; goal 19 open; no findings; one
completion note; claims `start` (released) and `resume` (`resumed`); one
operator decision (`resume`, `accepted`); the recovery view refuses a
further resume ("a finished task is not run again"). Tasks 1, 4, 5 and 6
are unchanged. 19 live model requests in total across all runs.

This is the first live `workflow_complete` and the first live rebind after
a restart. The start and the resume requests were sent by the assistant with
the phrases, under the owner's authorization for the run; the GET approval
was the owner's, in the panel.

Evidence: `~/artex-pilot-19c/evidence/task7` (22 files, `MANIFEST.sha256`;
database dump without credential or secret rows; no token-like string
found). The worker container is kept, stopped, as `pilot19c-task7-worker`.
Panel, runner and target are stopped.

Found by the run:

- **A start or resume needs an unexpired access token.** The task claim
  checks `expires_at > now()` on the stored credential, although the
  provider can refresh by itself. With one-hour tokens the operator has to
  refresh the account first, and the error says "consent … revoked or
  expired, or the login session changed", which is not the cause. For 20C:
  either refresh inside the start/resume, or name the cause.
- Not exercised live: a kill instead of SIGTERM, a failed request, expired
  consent, a restart after the GET.

## 20C. Failure conformance, usage limits, usage ledger, reliability

Authorized by the owner ("Go ahead with Phase 20C"). Mock inference and
synthetic fixtures only: no live model request, no new pilot, no resume of a
historical task. No new execution tool; the ordinary ChatGPT Plan task
selector stays off. Historical evidence, pilot database and containers were
not touched. Migration `0045` is new; no committed migration was changed.

### Limits

These are ARTEX's development limits. They say nothing about what a ChatGPT
subscription allows.

| Limit | Default | Setting | Where it is enforced |
|---|---|---|---|
| Model requests per synthetic pilot task | 5 | `ARTEX_PLAN_TASK_REQUESTS` (1–5; 5 stays the ceiling) | Task budget, at reservation |
| Live requests per account per UTC day | 10 | `ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS` (1–100000) | Ledger count, at reservation |
| Live requests system-wide per UTC day | 20 | `ARTEX_PLAN_SYSTEM_DAILY_REQUESTS` (1–100000) | Ledger count, at reservation |
| Active live tasks per account | 1 | fixed | Prepare, start and resume, under the account admission lock |
| Automatic live retries | 0 | none: there is no setting | — |

A limit cannot be switched off: zero, a negative number or text is a
startup error, and a missing configuration has the defaults. A request a
daily limit refuses is not sent and not recorded; the task is held with a
reason that names the limit ("this ChatGPT account has used its daily live
model request limit (10 of 10, UTC day); the model was not asked"). A start
or a resume at a limit is refused (409) before the task is claimed.

All reservations of a day take one transaction-level advisory lock before
counting, so concurrent conversations and several panel processes on one
database cannot pass a limit together.

### Usage ledger (migration 0045)

`chatgpt_plan_usage_ledger`: one row per model request, written in the same
transaction as the reservation: request id, task, account, user, model,
route (`live` or `mock`), conversation, attempt number, UTC day, state,
failure label, token counts, times. It holds no content. The task's own
request rows are deleted with the task; ledger rows are not, so deleting a
task does not give its requests back. A trigger allows a row to be finished
once and refuses every other update and every delete. Existing request rows
were copied in by the migration (pilot tasks as `live`).

`GET /api/chatgpt-plan/usage?days=N` returns the caller's own ledger by day
and by task, the limits, what remains today, and `automatic_live_retries: 0`.
The recovery page has a read-only "ChatGPT Plan model request usage" block.

### Failure conformance

- `chatgptplan/testdata/live_response_shapes.json` holds the shapes of the
  18 accepted live responses of tasks 4–7 and the label of the one rejected
  response of run 1. It was derived from the preserved transcripts and logs,
  read-only, by `~/artex-pilot-19c/investigation/shapes/extract.py`: block
  types, tool names, byte sizes, token counts. No text, no arguments, no
  identifiers. No live request was sent to collect it.
- `chatgptplan/conformance_test.go` rebuilds a stream of each recorded
  shape with synthetic content and requires the provider to accept it; it
  also covers first events of any size, and the classification of each
  failure (403, 429 as a rate limit and as a usage limit, 500, 502, 503
  plain and with its usage codes, JSON with status 200 as in run 1, a
  failure inside a stream, a stream cut before completion), with the
  message text checked absent from the error and the shape. A 200 that is
  not a stream is still refused.
- **Limit of this evidence:** before 20C nothing recorded the event
  sequence of a live response, only what was parsed from it. The recorded
  shapes therefore prove what the provider accepted, not every event the
  route sent. From 20C on, each response is recorded as a content-free
  shape (`chatgpt_plan_response_shapes`: HTTP status, outcome, label, event
  types with counts and byte sizes), so the next authorized live run adds
  real event sequences without storing a body or a header.
- Failure labels (`chatgptplan.FailureLabel`) are a fixed set and are what
  the ledger and the hold reason show.

### Bounded 503 backoff (mock only)

`Continuation.TemporaryRetries` with `Retryable` and `RetryDelay`: a request
that failed with HTTP 503 before any stream began may be sent again, at most
the configured number of times. Each retry is reserved, counted against the
task budget and the daily limits, and has its own ledger row with its
attempt number. A usage-limit refusal, a 500, an in-stream error and
anything else are never retried; cancellation ends the wait.

The count comes from a server field that only tests set. No environment
variable, option or API sets it, and `TestPhase20CLimitConfiguration`
checks a new panel has zero. Live requests are not retried.

### Findings of the independent review

| Finding | What was done |
|---|---|
| Atomic account-level admission across panel processes | Prepare, start and resume take `AcquireChatGPTPlanAccountAdmission` (a session advisory lock per account) around the "one live task per account" check and the write that follows. 12 concurrent prepares through two panels on one database: exactly one 201 |
| OAuth expiry and consent error classification | The start and the resume refresh an expired access token before the claim (the cause of task 7's first refused start). `ChatGPTPlanRunRefusal` returns one code per cause (not owner, consent revoked, consent expired, session changed, account gone, account disconnected, scopes, profile changed, access token expired); each has its own sentence, and a token that cannot be refreshed says "consent is not affected" |
| Abrupt termination with the production provider | `server/phase20c_kill_test.go`: a child process runs a pilot panel with the production provider on the mock transport and SIGKILLs itself at a checkpoint; the parent keeps runner, sandbox and mock, starts a new panel on the same database and data directory, and resumes. See below |
| Transcript reconciliation durability and idempotency | The side file and the rewritten transcript are written to a temporary file, synced, renamed, and the directory synced. A repeated reconciliation after a crash at any step moves nothing twice (entries are matched by UUID), removes stale temporary files, and sets an unreadable side file aside instead of overwriting it |
| Zero-goal completion | "No goal is open" no longer means "the goals are met". No goal at all, or goals that are abandoned rather than met, end as `workflow_complete` with a reason ("the task has no goal…", "1 of 2 goals were met…"). Only a task whose every goal is met is `goals_verified` |
| HTTP shutdown timeout of task 7 | Cause found and fixed, below |

### The shutdown timeout of task 7

The panel's last stop after task 7 logged `http shutdown failed: context
deadline exceeded` ten seconds after "shutting down" and exited 1.
`http.Server.Shutdown` waits for open requests and does not cancel them.
The event streams (`/api/logs/stream`, `/api/exploration/activity/stream`,
the shared-browser stream) waited only on their request, so with a browser
page open they stayed open until the ten seconds ran out. The first stop of
that run had no page open and exited in one second.

No data was at risk: the task had finished, and the drain that follows the
HTTP shutdown ran. The streams now end when the panel's context ends
(`Server.streamContext`). `TestPhase20CEventStreamsEndAtShutdown` holds two
streams open on a real HTTP server, shows that the shutdown waits while the
panel runs, and that it returns at once after the panel's context ends.

### A panel killed with SIGKILL

`TestPhase20CKilledPanelRecoversPodman`, production provider, mock
transport, real runner and Podman sandbox, budget 5:

| Killed at | State found by the next panel | After the owner's resume |
|---|---|---|
| Approval pending (GET not approved) | Held; approval request still pending; 3 requests; target not contacted | Same approval request; after approval one GET; `done`, `workflow_complete`, 5 requests |
| Dispatch admitted (approved, not yet executed) | Held; runner receipt `reserved`; target not contacted | Approval not asked again; one GET; `done`, `workflow_complete`, 5 requests |
| Execution returned (GET ran, output lost with the panel) | Held; runner receipt `completed`; target contacted once | GET **not** sent again; the model is told the action ran and its output was not kept; the task is not reported complete and ends held at 5 of 5 requests |
| Tool call completed (result stored) | Held; target contacted once | Stored result delivered; approval not asked again; `done`, `workflow_complete`, 5 requests |

In every case: nothing is sent or run before the owner's resume with the
phrase; resume without the phrase is 400; at most one GET reaches the
target, one admission, one dispatch; at most 5 model requests; at most one
approval request is put to a person.

Found by the harness and fixed: after a kill at "tool call completed" the
resumed call asked for a second approval of a GET that had already run and
then waited on it. A completed call now reuses its own human approval
(`ChatGPTPlanCallApprovalUnrefused`).

### Files

- `db/migrations/0045_chatgpt_plan_usage_ledger.sql`, `db/chatgpt_plan_usage.go`,
  `db/chatgpt_plan_budget.go`, `db/chatgpt_plan_consent.go`,
  `db/chatgpt_plan_continuation.go`, `db/exploration.go`
- `agent/continuation.go`, `agent/continuation_transcript.go`,
  `agent/planner_progress.go`
- `chatgptplan/shape.go`, `chatgptplan/compat_provider.go`,
  `chatgptplan/production_provider.go`, `chatgptplan/testdata/live_response_shapes.json`
- `server/chatgpt_plan_pilot.go`, `server/chatgpt_plan_operator.go`,
  `server/chatgpt_plan_usage.go`, `server/chatgpt_plan.go`, `server/server.go`,
  `server/sharedbrowser_api.go`
- `web/src/app/(main)/system/intercept/reconciliation/page.tsx`
- Tests: `db/chatgpt_plan_usage_test.go`, `agent/phase20c_test.go`,
  `agent/continuation_transcript_test.go`, `chatgptplan/conformance_test.go`,
  `server/phase20c_limits_test.go`, `server/phase20c_kill_test.go`; fixture
  changes in `server/phase19_pilot_test.go` and `server/phase20b_durable_test.go`

### Tests

| Test | What it shows |
|---|---|
| `TestPlanDailyLimitsAreAtomicAndTheLedgerIsDurable` (db) | 24 concurrent live reservations over two database handles, limit 4: 4 reserved, 20 refused. System limit; mock route unlimited; ledger finished once, never edited or deleted; kept when the task is deleted; another user reads nothing |
| `TestPlanResponseShapeStoresNoContent` (db) | Text passed as a label or event type is not stored; shapes are append-only |
| `TestPlanAccountAdmissionLock` (db) | One holder per account; other accounts not blocked |
| `TestVerifiedOutcomeNeedsEveryGoalMet` (agent) | No goal, abandoned goal, partly met goals: `workflow_complete`; all met: `goals_verified`; open goal: continue |
| `TestMeteredDailyLimitsRefuseBeforeSending` (agent) | A refused request is not sent and not recorded; the task is held |
| `TestMeteredTemporaryRetryIsOptInAndBounded` (agent) | Off by default; on: bounded, each retry counted, stops at the budget, at the daily limit, on other errors, on cancellation |
| `TestReconcileTranscriptIsIdempotentAcrossACrash` (agent) | Repeated reconciliation, stale temporary files, unreadable side file |
| `chatgptplan` conformance tests (5) | See "Failure conformance" |
| `TestPhase20CLimitConfiguration` (server) | Defaults 5/10/20; settings; a limit cannot be disabled; no retries on a new panel |
| `TestPhase20CAccountDailyLimitPodman`, `TestPhase20CSystemDailyLimitPodman` | Full pilot run stopped by a daily limit: hold reason, ledger, recovery view, resume and start refused, usage route, ledger kept after the task is deleted |
| `TestPhase20CTemporaryFailureBackoffIsOffForLiveRequestsPodman` | Default: a 503 holds the task after one request. With the test hook: two 503 then an answer; retries end; 429 usage limit and 500 not retried; shapes recorded |
| `TestPhase20CStartRefreshesAnExpiredAccessTokenAndNamesRefusals` | Expired token refreshed once at start; unrefreshable token and expired or revoked consent each named; nothing claimed by a refused start |
| `TestPhase20CConcurrentPreparesAdmitOne` | Two panels, 12 concurrent prepares, one task |
| `TestPhase20CEventStreamsEndAtShutdown` | The shutdown fix |
| `TestPhase20CKilledPanelRecoversPodman` (4 cases) | The table above |

### Runs

Guarded regression, tree `51d7931b` + the 20C changes, 2026-12-12
20:16–20:42, logs in `~/artex-pilot-19c/investigation/regress-20c`. Fresh
database per package in the test PostgreSQL container; aborted beforehand if
a container in the runner's name range existed.

| Step | Result |
|---|---|
| `go vet` chatgptplan, server, agent, db, sandbox, intercept, guard | pass |
| chatgptplan, race | ok |
| agent, full | ok |
| agent, race selection (incl. `TestMetered`, `TestVerifiedOutcome`, `TestReconcileTranscript`) | ok, no race |
| intercept + guard, race | ok |
| db, full | ok |
| db, race selection | ok, no race |
| sandbox, Podman | 106 pass, 0 fail, 2 Kubernetes skips |
| server, race selection (Phase 19, 20A, 20B, 20C incl. the kill harness) | 35 top-level pass, 0 fail, no race |
| server, full, Podman: first run | **stopped by a panic** in `TestStreamLogsStopsWhenPasswordVersionChanges`: `streamContext` used the panel context of a `Server` that the test builds without one. Fixed with a nil check |
| server, full, Podman: rerun after the fix (20:44–21:06) | 942 pass, 1 fail, 44 skip. The failure is `TestTaskArchiveSandboxDocker`, as in 20A and 20B (it needs a real Docker daemon) |
| Containers before and after, both runs | unchanged |
| Frontend: all `test:*` scripts, `tsc --noEmit`, `build:static` | pass |

After the nil check only the full server suite was run again; the other
packages do not include `server/server.go`. Not run: the full server and
agent suites under the race detector, Kubernetes, a browser check of the new
usage block (it type-checks and builds).

### Remaining limitations

- **No live validation of anything in 20C.** Limits, ledger, refresh at
  start, shapes, kill recovery: mock transport only.
- **Conformance evidence is derived.** No real event sequence exists yet;
  the first live run after 20C will record them.
- **Backoff is not available for live use**, by design. Enabling it needs
  code and a new authorization.
- **The daily limits count requests ARTEX reserved**, by UTC day. They do
  not know about use of the same ChatGPT account outside ARTEX and are not
  a model of the subscription's limits.
- **A GET whose output died with the panel is not recoverable.** The task
  ends held at its budget; the operator sees why. Recovering the body from
  the recorded traffic is not implemented.
- **Kill coverage is four checkpoints of the GET's tool call.** A kill in
  the middle of a model stream, during the resume itself, or of the runner
  or database was not tested in 20C (stream and runner cases have Phase 17
  and 18 tests with the mock provider only).
- **The admission lock needs one PostgreSQL.** It is an advisory lock; it
  does nothing across separate databases.
- **Response shapes have no retention rule** and no UI; they are small and
  append-only.
- Ledger rows backfilled by the migration carry the route inferred from the
  task (pilot = live), not observed.
- Still as before: one tool (`fixture_http_get`), one target, no ordinary
  task selector, the pilot directory's isolation limits from Phase 19.

### Readiness for the next phase

GO for a **supervised live validation of 20C** (one synthetic pilot task
under the new limits, with a planned SIGKILL instead of SIGTERM), if the
owner authorizes it: it is the cheapest way to turn the mock-only results
above into live ones and to collect the first real response shapes.

NO-GO, for now, for anything wider: more tools, real targets, the ordinary
task selector, or live retries. Those should wait for that live run.
