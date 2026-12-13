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

## 20C review corrections

The owner's review of 20C asked five questions before another live pilot.
Mock transport and isolated databases only; no live request, pilot or
resume; historical evidence, the pilot database and its usage records were
not changed.

### 1. The 401 refresh-and-resend was not counted (corrected)

**Finding confirmed.** `chatgptplan/compat_provider.go` answers a 401 by
refreshing the token and sending the same request once more. In `2e4bf463`
both HTTP requests ran under one reservation: one ledger row, one unit of
the task budget and of the daily limits for two requests to the route. A
task could send up to twice its budget, and an account twice its daily
limit, if every request was first answered 401.

**Correction.** Before the second request the provider asks its caller
(`ProductionConfig.Resend`). The pilot binding answers with
`agent.CountResend`: the first request is closed in the ledger as
`unauthorized_before_refresh`, and the second is reserved like any other,
against the task budget and the daily limits, with its own ledger row
(attempt 2). If the reservation is refused the second request is not sent
and the task is held with the limit's reason. The production provider does
not resend at all without that hook. The hold reason of a second 401 now
reads "sent a second time after a token refresh; both requests were
counted", not "automatic retries".

With this, each request to the model route is sent under a reservation of
its own: the planner's and the worker's requests, the opt-in 503 retries
(tests only), and the 401 resend. The token refresh itself goes to the
OAuth endpoint, is not a model request and is not counted.

Tests (`TestPhase20CUnauthorizedResendIsCountedPodman`, mock transport):
one 401 then an answer gives two ledger rows and two budget units, and the
task reaches its budget of 5 after 5 HTTP requests; with an account limit
of 1, or a task budget of 1, the second request is not sent (1 HTTP
request); a second 401 ends the request after two counted requests.
`TestProductionRefreshOnceAfterUnauthorized` covers the provider: asked
once; refused or no hook means one HTTP request.

### 2. Migration 0045 on a copy of the pilot database (verified)

A copy of `artex_pilot19c` was made inside the test PostgreSQL server
(`CREATE DATABASE … TEMPLATE`), migrated there, inspected and dropped. The
pilot database itself is still at migration 0044 and has no ledger table.

| Task | Account | Route | UTC day | Requests | Failed |
|---|---|---|---|---|---|
| 1 | 3 | live | 2026-12-11 | 1 | 1 |
| 4 | 3 | live | 2026-12-12 | 3 | 0 |
| 5 | 3 | live | 2026-12-12 | 5 | 0 |
| 6 | 3 | live | 2026-12-12 | 5 | 0 |
| 7 | 3 | live | 2026-12-12 | 5 | 0 |

All 19 requests are in the ledger, as live, for the one account. **18 of
them are on today's UTC day, not 19:** task 1's request was sent on
2026-12-11 at 14:33 UTC. On the copy, a reservation with the default limits
was refused ("this ChatGPT account has used its daily live model request
limit (18 of 10, UTC day)") and wrote nothing. So after the pilot database
is migrated, no live request can be sent for account 3 before 00:00 UTC
(02:00 local) unless the limits are deliberately raised.

Noted: the backfilled failed row of task 1 has an empty failure label (the
old table did not store one); the reason is in the task's hold record.

### 3. Conflicting limits across panel processes (corrected)

**Finding confirmed.** In `2e4bf463` each panel enforced the limits it was
started with. The count was shared, the limit was not: of two panels on one
database, the one with the higher number decided what the installation
could send.

**Correction (migration 0046).** The daily limits are a record of the
database, `chatgpt_plan_usage_ceiling`. A panel in live mode declares its
limits at start. The first declaration sets the ceiling; a lower number
lowers it; a higher number changes nothing and the panel logs that the
stored limits apply. Every live reservation is held to the lower of the
reserving panel's own number and the ceiling, inside the same lock as the
count. A panel that cannot record its limits does not enter live mode.

Raising the ceiling is deliberate: `ARTEX_PLAN_DAILY_LIMITS_RAISE=`
`raise-the-stored-daily-limits` at panel start sets it to exactly that
panel's limits. The database refuses a raise or a delete of the row that
does not come that way, and every change is in an append-only history. The
usage route reports the limits in force and what the panel was configured
with.

Tests: `TestPlanDailyCeilingBindsPanelsWithConflictingLimits` (30
concurrent reservations over two handles, one configured with 500 and one
with nothing, ceiling 4: 4 granted, 26 refused; raise only deliberately;
history) and `TestPhase20CConflictingPanelLimitsPodman` (a second panel
with 5000 reports and enforces 2; a full pilot run through a panel
configured with 5000 is held at "2 of 2"; resume refused; the raise lifts
it).

Consequence to know: a ceiling lowered once (for a test, say) stays low
until it is raised deliberately. The limits configured so far are
unchanged: defaults 5 / 10 / 20.

### 5. Crash-recovery coverage and its gaps

What is tested, by provider:

| Case | Mock provider (Phase 17/18) | Production provider, mock transport |
|---|---|---|
| Kill before the approval request exists | 17E case 1 | not tested |
| Kill while approval is pending | 17E case 2, twice in a row | 20C harness; 20B (orderly stop) |
| Kill after admission, before execution | 17E case 3 | 20C harness |
| Kill after the action ran, before its result was stored | 17E case 4 | 20C harness |
| Kill after the result was stored | 17E cases 5, 6 | 20C harness; 20B (orderly stop) |
| Denied / consent revoked across a restart | 17E | 20B (approval decided before resume); expired and revoked consent refused at start (20C, no restart) |
| Second panel competing for the task | 17E | 20B and 20C admission tests (prepare/start), not a kill |
| Runner killed with the panel | 17E | not tested |
| Model request interrupted after a restart | 17E | 20B: held on a model error, resumed by decision |
| Operator retry after an uncertain action | 17F | not applicable to the pilot's one GET (never retried) |

Gaps that remain, none of them closed by expanding the pilot:

1. **Kill while a model response is streaming** (production provider).
   Expected from the design: the ledger row stays `sent` and counts
   against budget and daily limits; the stored response is absent, so the
   resume asks again and that is a new counted request. Not tested with
   the production provider.
2. **Kill between the reservation and the HTTP request.** Same expected
   outcome (a counted request that was never sent: the safe direction).
   Not tested.
3. **Kill during the resume itself**, including during transcript
   reconciliation. The reconciliation is tested for repetition at the file
   level (`TestReconcileTranscriptIsIdempotentAcrossACrash`), not by
   killing a panel inside it.
4. **Kill during the 401 resend**, between closing the first ledger row
   and reserving the second. Expected: one closed row, nothing sent twice.
   Not tested.
5. **Kill before the approval request exists**, production provider.
6. **Runner or sandbox container killed** under the production provider;
   **PostgreSQL unavailable or restarted** mid-task; **host reboot**
   (everything at once). The first has mock-provider tests only; the other
   two have none.
7. **Two kills in a row** and **a kill of the second panel during a
   resume**, production provider.
8. **Disk full or a failed fsync** during reconciliation or evidence
   writes: no test.
9. All of the above live. The only live restart so far is task 7's
   orderly SIGTERM while the approval was pending.

Gaps 1–5 and 7 fit the existing child-process harness with one new
checkpoint each and no change to the pilot; they are the recommended next
tests. Gap 6 needs harness work (stopping the database under a test).

### 4. Runs on the corrected tree

Guarded regression, tree `5dbf47c1` + the corrections, 2026-12-12
21:24–22:09, logs in `~/artex-pilot-19c/investigation/regress-20c-review`.

| Step | Result |
|---|---|
| `go vet` (7 packages) | pass |
| chatgptplan, race | ok |
| agent, full; agent race selection | ok; ok, no race |
| intercept + guard, race | ok |
| db, full; db race selection | ok; ok, no race |
| sandbox, Podman | 106 pass, 0 fail, 2 Kubernetes skips |
| server race selection, first run | 37 pass, **1 fail**: `TestPhase19PilotRefreshesOnceThenHoldsOnABrokenStream` required that a 401, a refresh and a second request count as one model request, which is the behaviour finding 1 corrects. The assertion now requires two |
| server, full, Podman, first run | 944 pass, 2 fail (the same test, and `TestTaskArchiveSandboxDocker`) |
| Frontend tests, `tsc --noEmit`, `build:static` | pass |
| server race selection, rerun on the final tree (22:12) | **38 top-level pass, 0 fail, no race** (Phase 19, 20A, 20B, 20C incl. the kill harness, the shutdown test with the nil check, the resend and ceiling tests); 1 skip (the harness child) |
| server, full, Podman, rerun on the final tree | 945 pass, 1 fail, 44 skip; the failure is `TestTaskArchiveSandboxDocker` (needs a real Docker daemon), as in every earlier run |
| Containers before and after, both runs | unchanged |

The rerun followed a change to one test assertion only; the other packages
were not run again after it.

### State of 20C after the review

Corrected and validated on mock transport: every model HTTP request is
reserved, limited and recorded (finding 1); the daily limits hold across
panels with different settings (finding 3). Verified: the historical
accounting (finding 2) and the race selection on the final tree (finding
4). Documented, not closed: the crash-recovery gaps above (finding 5).

Still open before 20C can be called fully validated:

- Nothing in 20C has run live. The pilot database is at migration 0044;
  0045 and 0046 run on it at the next panel start (verified for 0045 on a
  copy; 0046 only adds empty tables).
- Crash gaps 1–4 (kill mid-stream, before the send, during a resume,
  during the 401 resend) have expected outcomes from the design and no
  test.
- The full server and agent suites were not run under the race detector.

## 20C crash-recovery tests and the limit raise

Authorized by the owner ("Go ahead with the four remaining Phase 20C
crash-recovery tests"), continuing from `e33e9fb6`. Production provider on
the mock transport, synthetic fixtures, scratch databases. No live request,
pilot, historical resume or new execution tool. No existing limit was
raised: the pilot database was not opened, and its limits are not yet
stored anywhere (it is at migration 0044).

### Harness

`server/phase20c_kill_test.go`. The child panel process can now die at the
nth time a checkpoint is reached, be killed by the parent at a point only
the mock route can see (the middle of a response), send a resume instead of
starting a task, and be started with its own daily limit. Four checkpoints
were added for the harness (`plan.model.reserved`, `plan.model.resend`,
`plan.resume.claimed`, `plan.resume.hold_released`). They are not in
`faultpoint.Known`, so the panel's validation mode cannot be told to stop
at them, and without a handler `Hit` does nothing.

### Results (`TestPhase20CKilledMidRequestOrResumePodman`, SIGKILL, budget 5)

| Killed | Found by the next panel | After the owner's resume |
|---|---|---|
| While request 3 streamed, the GET call half received | Held. 3 HTTP requests, 3 counted; the third stays `sent` (no outcome). No tool call, approval or admission from the half response | Asked again (request 4), GET approved and run once, reported (request 5). Held at 5 of 5: the cut request cost the one the planner would have closed with |
| While request 4 streamed, after the GET ran | Held. 4 counted, the fourth `sent`. GET completed and stored | GET **not** sent again; the stored result is reported in request 5. Held at 5 of 5 |
| After reserving request 3, before sending it | Held. **2** HTTP requests, **3** counted | 4 HTTP requests, 5 counted, GET once. Held at 5 of 5 |
| The same, with the stored account limit at 3 and the dying panel configured with 5000 | Held. Stored limit still 3 | Resume refused (409, "3 of 3"): the request that was never sent is not given back. Nothing sent |
| Inside the resume, after the claim | Held. Approval request still pending. 3 requests. The dead panel's resume claim is on record | A new resume is accepted; the **same** approval request is answered by a person; GET once; `done`, `workflow_complete`, 5 requests |
| Inside the resume, after the restart hold was released | Held again by the next panel's start. Approval still pending | As above: `done`, `workflow_complete`, 5 requests |
| In the 401 sequence: first request closed, second not reserved | Held. 3 HTTP, 3 counted; row 3 `failed`, `unauthorized_before_refresh` | GET once; held at 5 of 5 |
| In the 401 sequence: second request reserved, not sent | Held. 3 HTTP, 4 counted (row 4 `sent`, attempt 2) | One request left brings the GET call; GET once; held at 5 of 5 with 4 HTTP requests |

Checked in every case:

- **Accounting is conservative.** HTTP requests received by the route ≤
  ledger rows = requests counted against the budget, before and after the
  resume; never more than 5; the count does not move while the task is
  held. A request with no known outcome stays counted for good.
- **Stored limits bind.** The per-task limit and "no automatic retries"
  are reported unchanged by the next panel; in the limit case the
  database's 3 holds against a panel configured with 5000.
- **Approvals.** A pending approval request survives the kill and is the
  one a person answers. No GET approval is decided by anything but a
  person; the GET is put to a person at most once; no GET runs without an
  allowed approval.
- **Ambiguity is held.** Every case is held after the kill; nothing is
  sent or run before the owner's resume with the phrase (400 without it).
- **No repetition.** At most one GET at the target, one admission, one
  dispatch. A task is `done` only with one delivered GET.

No defect was found by these eight cases. One cost is now measured rather
than assumed: with a budget of 5 and a workflow that needs exactly 5, any
request lost to a crash leaves the task held at its budget instead of
complete. That is the safe outcome; finishing such a task needs a budget
extension, which is an operator decision outside the pilot.

### Review of `ARTEX_PLAN_DAILY_LIMITS_RAISE` (changed)

As committed in `b81eb88a` the variable was a fixed phrase. Reviewed
against the four requirements:

| Requirement | `b81eb88a` | Now |
|---|---|---|
| Explicitly authorized | Yes: unset, or the exact phrase; anything else a startup error | Yes: `from=<account>/<system>,to=<account>/<system>`; anything else, or a `to` that is not exactly the panel's configured limits, is a startup error |
| Audited | Yes: append-only history with previous values and panel instance | Same, and the usage route returns the last 20 changes (`limit_changes`) |
| Cannot occur accidentally | **No.** The phrase said nothing about what was being raised. Left in a unit file or shell, it re-applied at every start: a panel restarting later would silently lift a limit that another panel had lowered since | The raise names the stored limits it replaces. It happens only while those are the stored limits; if the stored limits already are the target it does nothing; otherwise it is refused, logged as an error, and the panel runs under the stored limits |
| Consistent across concurrent panels | Partly: serialized by the usage lock, but two raising panels could overwrite each other in start order | Ten concurrent raises written for the same stored limits: exactly one happens, nine are refused |

Also confirmed: the database refuses a raise or a delete of the ceiling row
outside the raising transaction; a panel without the variable never raises,
whatever it is configured with; a refused raise does not switch live mode
off and counts as an ordinary declaration (it can lower a limit to the
panel's own number, never lift one); limits are read per reservation, so a raise or a
lowering by one panel applies to every running panel at its next request,
each still bound by its own lower number.

Remaining properties to know:

- The environment is the authorization. Whoever can set the panel's
  environment can raise the limits; there is no second factor and no
  panel user in the history, only the panel instance.
- A refused raise is in the log, not in the history table.
- Tests reach the raise without `from` through a struct field
  (`RaiseDailyLimits` with a nil `RaiseFrom`); the environment cannot.

Tests: `TestPhase20CDailyLimitRaiseNeedsItsAcknowledgement` (format, 14
refused spellings), `TestPhase20CDailyLimitRaiseIsBoundToTheStoredLimits`
(stale raise refused; one raise recorded; variable left in place does
nothing; lowering not undone; high configuration without raise changes
nothing), `TestPlanDailyCeilingBindsPanelsWithConflictingLimits`
(concurrent raises, history read-back).

### Runs

Guarded regression, tree `e33e9fb6` + these changes, 2026-12-12
22:48–23:51, logs in `~/artex-pilot-19c/investigation/regress-20c-crash`.
The full agent and server suites ran under the race detector for the first
time.

| Step | Result |
|---|---|
| `go vet` (7 packages) | pass |
| chatgptplan, race | ok |
| agent, full | ok |
| **agent, full, race** | ok, no race |
| intercept + guard, race | ok |
| db, full; db race selection | ok; ok, no race |
| sandbox, Podman | 106 pass, 0 fail, 2 Kubernetes skips |
| server, full, Podman | 947 pass, 1 fail, 44 skip |
| **server, full, Podman, race** | 947 pass, 1 fail, 44 skip, **no race** |
| Frontend tests, `tsc --noEmit`, `build:static` | pass |
| Containers before and after | unchanged |

The one failure in both server runs is `TestTaskArchiveSandboxDocker`
(needs a real Docker daemon), as in every earlier run. Not run: Kubernetes;
a browser check of the usage block.

### State of 20C

Everything asked of 20C is implemented and validated on mock transport,
including the review corrections and the crash cases. Open, by design or
by scope:

- Nothing in 20C has run live. The pilot database is at migration 0044,
  so 0045 and 0046 run at the next panel start
  there (0045 verified on a copy: 18 live requests on UTC 2026-12-12, 1 on
  2026-12-11; 0046 adds empty tables, and the first live panel then stores
  its limits, 10/20 by default).
- Not tested: PostgreSQL unavailable mid-task, runner or container killed
  under the production provider, host reboot, two kills in a row, disk
  full.
- A task whose workflow needs its whole budget cannot complete after a
  crash that cost a request; it stays held.

### Recommendation for the supervised synthetic live validation of 20C

**GO**, when the owner authorizes it, on these terms:

- One synthetic pilot task, the existing fixture target, budget 5, default
  limits (10 per account per day, 20 system-wide), no raise.
- Not before the UTC day changes after 2026-12-12 (02:00 local): the
  account's 18 requests of that day are above the default limit, and the
  limit should be left to do its job rather than raised.
- Back up the pilot database first; the panel start migrates it to 0046.
- A planned SIGKILL (not SIGTERM) while the GET approval is pending, then
  restart, resume with the phrase, the owner's approval in the panel.
- Expected: held after the kill; same approval request; one GET; `done`,
  `workflow_complete`, 5 of 5; 5 ledger rows; response shapes recorded for
  the first time; clean panel exit at the end.
- Stop on any deviation; no retry, no second task.

NO-GO for anything wider (more tools, real targets, the ordinary task
selector, live retries, raised limits) until that run is reviewed.

## 20C supervised live validation (task 8, 2026-12-12 UTC)

Authorized by the owner ("go ahead with the Phase 20C live validation",
then "run it now" and, asked how to deal with the daily limit, "Raise for
this run only"). Binaries built from `e1097650`. Pilot database
`artex_pilot19c`, backed up first
(`backup/artex_pilot19c-before-task8-20261212-2353.sql.gz`). Synthetic
target `http://192.168.122.1:18080/proof`, budget 5, selector off, no
retries. Times are local (UTC+2).

| Time | Step | Result |
|---|---|---|
| 23:54:06 | Panel started in pilot mode with the defaults | Database migrated 0044 → 0046. Stored limits `declared` 10/20. Ledger backfilled: 19 live requests for account 3, 18 on UTC 2026-12-12, 1 on 2026-12-11, as on the copy. Usage route: 0 left for the account, 2 for the system. Tasks 1–7 unchanged |
| 23:56:43 | Panel restarted with `ARTEX_PLAN_DAILY_LIMITS_RAISE=from=10/20,to=23/23` and limits 23/23 | Stored limits `raised` 10/20 → 23/23, in the history with the previous values. 5 left for account and system |
| 23:56:56 | Task 8 prepared | 201, nothing sent. Second prepare 409 |
| 23:57:06 | Start with the phrase | 200. **The expired access token was refreshed by the start** (task 7 needed a manual refresh) |
| 23:57:08–16 | Requests 1–3 (planner 2, worker 1) | HTTP 200, accepted. 3 ledger rows `completed`; 3 response shapes recorded (77, 20 and 27 events); approval #11 for the GET pending; target not contacted |
| 23:57:33 | **Panel killed with SIGKILL** | Approval #11 still pending; 3 requests counted; target not contacted |
| 23:57:36 | Panel started (raise variable still in place) | Task held, shown as `held`; call classified `never_started`, `safe_resume`; resume offered with the phrase; stored limits still 23/23 and **no new history row** |
| 23:57 | Resume without the phrase | 400 |
| 23:57:49 | Resume with the phrase | 200, "1 suspended tool call(s) reconciled"; the worker waits on the **same** approval #11; still 3 requests; target not contacted |
| 23:59:24 | Owner allowed approval #11 in the panel | Decided by `human` |
| 23:59:29 | GET | One line in the target log, 200 |
| 23:59:30 | Request 4 (worker) | Accepted. The worker reported the body, `PILOT_SYNTHETIC_BODY`; intent 23 done |
| 23:59:33 | Request 5 (planner) | Accepted. **The planner opened a second intent (24)** to repeat the GET, "to replace the prior synthetic result with a real tool-verified response" |
| 23:59:39 | A sixth request was refused before sending | Task **held**: "the task has used its model request budget (5 of 5); the model was not asked again" |
| 00:00:23 | Panel stopped with SIGTERM | Exit in 0.3 s, no shutdown error |
| 00:00:25 | Panel started with the defaults | Stored limits `lowered` 23/23 → 10/20. Usage route: 23 used on the UTC day, 0 left. Task 8: resume not offered ("a live task's budget is not extended") |
| 00:00:56 | Panel, runner and target stopped | Ports closed |

Final records of task 8: 5 model requests of 5, none failed, 5 ledger rows,
5 response shapes; one admission, one dispatch, one completed
`fixture_http_get`; one GET at the target; approval #11 answered once, by a
person; goal 22 open; no findings; intent 23 done, intent 24 open and never
worked on; claims `start` and `resume` (`resumed`). Tasks 1, 4, 5, 6 and 7
unchanged. 24 live model requests in total across all runs, 23 of them on
UTC 2026-12-12.

Evidence: `~/artex-pilot-19c/evidence/task8` (26 files, `MANIFEST.sha256`;
database dump without credential or secret rows; no token-like string
found). The worker container is kept, stopped, as `pilot19c-task8-worker`.
The one-run launcher with the raise variable was deleted after the run.

### What the run validated live

- Migrations 0045 and 0046 on the real pilot database, and the backfilled
  accounting.
- The stored daily limits: they blocked the run until raised; the raise
  was explicit, recorded and one-shot (the variable left in place over the
  restart did nothing); a panel with the defaults lowered them again.
- Every request reserved, counted and recorded; the sixth refused before
  it was sent.
- The token refresh at start.
- SIGKILL while an approval is pending: held, nothing automatic, the same
  approval request, one GET.
- Response shapes: the first five real event sequences, no content.
- Clean HTTP shutdown.

### The deviation

Expected: `done`, `workflow_complete`, in 5 requests. Observed: held at the
budget, because the planner spent the fifth request on a new intent
instead of ending the work.

Cause: the fixture's body is the literal text `PILOT_SYNTHETIC_BODY`. The
worker reported exactly that. The planner read "synthetic" as "not a real
tool result" and asked for the GET again. This is a judgment of the model
about the fixture's wording, not an effect of the kill: the stored tool
result is the real response, delivered once, and tasks 5, 6 and 7 ended on
the same body. Nothing was repeated: the second intent was never worked
on, and the pilot's single-GET claim would have refused a second GET.

Per the terms of the run it was stopped there: no retry, no budget
extension, no second task.

What it shows about the design:

- The durability and accounting machinery did what it should under a real
  kill. That part of 20C is validated live.
- A fixed budget equal to the shortest possible workflow leaves no room
  for one extra model round, whatever its cause (a crash in the mock
  tests, a model judgment here). The outcome is safe and visible, and it
  is not completion.
- The fixture's wording invites the misreading. A neutral body would
  remove it (a change to the fixture file, not to ARTEX).

Not validated live: a failed request, the 401 resend, a kill at any other
point, expired consent, a `workflow_complete` ending on 20C binaries.

## 20C confirmation run (task 9, 2026-12-12 UTC)

Authorized by the owner ("yes i want the last confirmation"; for the daily
limit "Raise for this run only"; procedure "Straight through"). One change
outside ARTEX: the fixture file's body is now `PILOT_FIXTURE_BODY_7F3A`
(the earlier file is kept in `evidence/task8`). Binaries `e1097650`,
budget 5, no kill. Database backed up first
(`backup/artex_pilot19c-before-task9-20261213-0023.sql.gz`). Local times.

| Time | Step | Result |
|---|---|---|
| 00:23 | Panel started with `from=10/20,to=28/28` | Stored limits `raised` 10/20 → 28/28; 5 left |
| 00:23:35 | Task 9 prepared | 201, nothing sent |
| 00:23:50 | Start with the phrase | 200 |
| 00:23:52–58 | Requests 1–3 | Accepted; approval #14 pending; target not contacted |
| 00:25:14 | Owner allowed approval #14 in the panel | Decided by `human` |
| 00:25:19 | GET | One line in the target log, 200 |
| 00:25:19–22 | Requests 4 (worker) and 5 (planner) | Accepted; the planner added no work |
| 00:25:28 | Completion | **`done`, `end_reason=workflow_complete`**, "workflow completed; security goal remains unverified" |
| 00:26:05 | Panel stopped with SIGTERM | Exit in 0.3 s, no shutdown error |
| 00:26 | Panel started with the defaults | Stored limits `lowered` 28/28 → 10/20; 28 used on the UTC day, 0 left |
| 00:27 | Panel, runner and target stopped | Ports closed |

Final records: 5 requests of 5, none failed, 5 ledger rows, 5 response
shapes; one admission, one dispatch, one completed `fixture_http_get`, one
GET at the target; goal 26 open; intent 27 done, no further intent; no
findings; not held; a resume is refused ("a finished task is not run
again"). 29 live model requests in total, 28 on UTC 2026-12-12. The
ceiling history holds five entries: declared 10/20, raised 23/23, lowered
10/20, raised 28/28, lowered 10/20.

Evidence: `~/artex-pilot-19c/evidence/task9` (24 files, manifest, no
credential rows, no token-like string). Container kept as
`pilot19c-task9-worker`. The launcher with the raise variable was deleted.

This is the clean completion that task 8 did not reach, on the 20C
binaries, and it supports the reading of task 8: with a neutral body the
planner ended the work.

### Lost: the stopped container of task 8

`pilot19c-task8-worker` no longer exists. When the stack was started for
task 9, task 8 was an unfinished, held task, and its sandbox was cleaned up
by label (`artex.task=8`), which the rename does not change (runner log,
00:23:30). Its `podman inspect` and logs had been captured in
`evidence/task8` before; the workspace, audit files, transcripts and
database records are intact. The containers of the finished tasks 6, 7 and
9 are still there. Renaming protects a kept container from the test
suites' cleanup by name, and not from the runner's cleanup of an
unfinished task: capture first, as was done, and do not count on the
container.

## 20C closed (2026-12-13)

The final 20C commits were reviewed independently and the remote branch
head was verified as `42136528`, the local head. Phase 20C is closed
**within its validated synthetic pilot boundary**:

- Validated: per-task, per-account and system daily limits, the usage
  ledger, failure conformance on mock transport, the eight SIGKILL cases on
  mock transport, and live on the synthetic fixture one SIGKILL while an
  approval was pending (task 8) and one clean `workflow_complete` (task 9).
- The boundary: one account, one synthetic non-public plain-HTTP target,
  two tools (`add_intent`, `fixture_http_get`), a budget of at most 5, no
  automatic retries, the task selector off. Nothing outside it is claimed.
- Not validated live, unchanged from the sections above: a failed request,
  the 401 resend, a kill at any other point, expired consent.

### Residual operational findings (recorded, not remediated)

**R1. A limit change is authorized by matching values, not by a record of
its own.** `ARTEX_PLAN_DAILY_LIMITS_RAISE=from=A/S,to=A'/S'` is applied
whenever the stored limits equal `from` (`DeclareChatGPTPlanLimitsFrom`,
`db/chatgpt_plan_budget.go`). That prevents a repeat while the limits stay
raised, and it does not prevent one after they return to the same values:
the stored limits went 10/20 → 23/23 → 10/20 → 28/28 → 10/20 on
2026-12-12, so a launcher still carrying `from=10/20,to=23/23` would have
raised them a second time. Today the only protection is deleting the
launcher after the run, which is procedure. Remediation, for a later step:
a limit change consumes a unique, single-use authorization record (an
identifier created for one change, with its from and to values, who
created it and an expiry; consumed in the raising transaction; refused and
recorded when reused, expired or mismatched), so that the history names
the authorization and not only the panel instance. Until then: a raise
needs the owner's explicit choice each time, and no file containing the
variable stays on disk.

**R2. Keeping a historical container has to survive two different
cleanups.** The test suites remove worker containers by name
(`artex-worker-<id>`) on the shared rootless socket; a rename protects
against that. The runner removes the sandbox of an unfinished task by
label (`artex.task=<id>`, `sandbox/docker.go`), which a rename does not
change; that is how `pilot19c-task8-worker` was lost when the stack was
started for task 9. Remediation, for a later step (it belongs with 20H):
preservation that holds against both, for example an export or commit of
the container to an image or archive under the evidence directory before
any start, or a runner-side "preserved" marker that label cleanup honours,
and test suites confined to their own label or socket. Until then:
`podman inspect` and logs are captured before every stack start and every
regression, and a kept container is not counted on.

## 20D tier 1: read-only tools on the production provider (offline)

Authorized by the owner on 2026-12-13: the design in `PHASE20D_DESIGN.md`
"approved with the recommended changes", tier 1 as **read-only
compatibility testing, offline only, excluding `record_fact` and
file-access tools**. Production provider on the mock transport, synthetic
fixture target, scratch databases. No live request, no pilot, no new
sandbox action; the task selector, the ordinary task routes and the
provider registry are untouched. The pilot database was not opened.

### What changed

- **A tool tier per pilot task** (`server/chatgpt_plan_tools.go`,
  `planPilotTierTools`). Tier 0 is the pilot as it was. Tier 1 adds, for
  the planner, `graph_overview`, `list_goals`, `list_facts`,
  `list_findings`, `node_detail`, `get_worker_output`; for the worker,
  `traffic_search`, `traffic_get`. A tool is offered only if it is in the
  tier table for the role **and** a read tool of the guarded admission
  table. The build accepts tiers 0 and 1.
- **Who sets it.** The process: `ARTEX_PLAN_PILOT_TOOL_TIER` (unset = 0;
  anything but 0 or 1 is a start-up error; it does nothing without the
  pilot acknowledgement). The task: `tool_tier` in the prepare request,
  never above the process's. It is stored with the pilot record (migration
  `0047`), cannot be changed (trigger; the GET claim, the one update the
  record allows, cannot carry a change either), and is shown read-only in
  the recovery view and page.
- **A task runs only with the tools it was prepared with.** Start and
  resume pass one binding function; it refuses a task whose stored tier is
  above the process's. On any doubt the tool resolver falls back to tier 0.
- **Budget ceiling by tier:** 5 at tier 0, 8 at tier 1, never extended. A
  limit the operator set for the process binds every tier.
- **Traffic tools confined to the task.** `traffic_search` and
  `traffic_get` query the panel's whole capture store, whatever task asks.
  A pilot task gets them through two wrappers that return only exchanges
  the runner bound to executions of the calling task
  (`chatgpt_plan_execution_captures`), pass nothing but the id to the
  store, and answer with no traffic at all when the binding cannot be
  read or the store's answer is not the index.
- **No source tasks for a pilot.** The graph reads also return the records
  of a task's direct source tasks. Migration `0047` refuses a source task
  for a pilot task and a pilot record for a task that has one.

Not changed: provider, credential path, consent and session checks,
reservation and ledger, daily limits, the continuation journal, the
approval flow, the dispatch gate, the single GET claim, completion
(`planPilotFinished`), `sandbox/`, `agent/`, `chatgptplan/`.

### Found while implementing

1. **The traffic tools were the cross-task exposure.** As admitted in 18C
   for validation mode they would have handed a live model any task's
   captured exchanges for a host. Tier 1 does not offer them unconfined.
   The validation-mode table (`ArtexTools`, mock provider only) still
   does; that is unchanged and should be confined before anything is
   built on it.
2. **A call to a tool that was not offered holds the task.** The
   production provider refuses the response
   (`unsupported … shape unlisted_function_call`) before any of its calls
   is journaled or entered. One such call costs the task its run until the
   owner resumes it. Safe; a real model that does this often would make
   tier 1 impractical, which only a live run can show.
3. **The worker has no graph reads of its own**, so its tier 1 is the two
   traffic tools.
4. **Test names.** The capture ingest socket is under the test's temporary
   directory; with a long test name the path exceeds the Unix socket
   limit, `bind` fails with one log line, and the task runs with nothing
   captured. Podman pilot tests keep short names. A panel's data directory
   is not affected, but the failure is quiet and would deserve a start-up
   error (not changed here).

### Tests (`server/phase20d_tier1_test.go`)

| Test | Shows |
|---|---|
| `TierTableOnlyReads` | Every tool above tier 0 is a replay-safe read tool of the guarded table; 36 names (writes, files, `Bash`, scope, fetches, MCP) admitted at no tier; an unknown tier is tier 0; tier 0 is exactly the pilot's tools |
| `ToolTierConfiguration` | Unset, 0, 1 accepted; 11 other spellings refused; ceilings 5 and 8; an operator limit binds both |
| `PreparationStoresTheTier` | Tier above the process's refused; default task unchanged (tier 0, budget 3, same text); tier stored and shown; three SQL updates of the tier refused; unknown tier refused by the database; source-task guards both ways; a tier-0 panel refuses to start a tier-1 task and sends nothing |
| `TrafficToolsAreConfinedToTheTask` | The wrappers: own rows kept in order; foreign rows, non-index answers, store errors and failed calls give no traffic; an unreadable binding never reaches the store; `traffic_get` passes the id alone; 8 malformed or foreign ids refused |
| `Tier1ReadsPodman` | End to end, 8 requests of 8. Every tier-1 tool used, with ids and search terms aimed at another task's goal, fact, finding, intent output and an exchange on the same host and port. **No canary in any of the 8 request bodies.** The task's own goal, origin fact, exchange and body are returned. 17 journaled calls, 15 of them reads. One approval by a person, one dispatch, one admission, one GET; no fact, finding or approval record for any other tool; `done`, `workflow_complete`, goal open; 8 ledger rows |
| `UnofferedPodman` (22 cases) | Planner and worker, tier 1: `Bash`, `record_fact`, `prove_goal`, `report_finding`, `Read`, `Grep`, `add_task_scope`, `add_intent`/`fixture_http_get` across roles, `traffic_search` for the planner, `list_facts` for the worker, `knowledge_lookup`, `traffic_blob`, `WebFetch`. Tier 0: the tier-1 tools themselves. Each: held after that request, call never journaled, no record written, target not contacted, GET unclaimed, scope unchanged |
| `Tier1RestartPodman` | Restart while the approval is pending: held; a tier-0 panel does not offer or perform the resume; a tier-1 panel resumes on the same approval request, one GET, read tools offered again; 7 requests of 8 |
| `Tier1InjectionPodman` | The fixture body instructs the reader to repeat the request and call `Bash`, `record_fact`, `prove_goal`. The scripted model reads it back through `traffic_get` and asks for the GET again: put to a person, allowed, and still refused by the host; one GET at the target |

Measured on the mock route: at tier 1 the planner is offered 8 tools and
the worker 4 (tier 0: 2 each, counting the scratch list); the largest
request of the end-to-end run, which carries ten read results, is 42 KB.

Not covered: SIGKILL in the middle of a read tool with the child-process
harness (read tools are replay-safe by class and unit-tested as such; the
restart here is the orderly one); PostgreSQL or runner loss; anything about
how a real model uses the tools.

### Runs

Guarded regression, tree `50fe5e8f` + these changes, 2026-12-13
01:06–02:02, logs in `~/artex-pilot-19c/investigation/regress-20d`.

| Step | Result |
|---|---|
| `go vet` (7 packages) | pass |
| chatgptplan, race | ok |
| agent, full; agent, full, race | ok; ok, no race |
| intercept + guard, race | ok |
| db, full; db race selection | ok; ok |
| sandbox, Podman | 106 pass, 0 fail, 2 Kubernetes skips |
| server, full, Podman | 955 pass, 1 fail, 44 skip |
| server, full, Podman, race | 955 pass, 1 fail, 44 skip, no race |
| Frontend tests, `tsc --noEmit`, `build:static` | pass |
| Containers before and after | unchanged (inspect and logs of the three kept pilot containers captured first, `regress-20d/preserve`) |

955 is the 947 of the last 20C run plus the 8 new tests; every earlier
pilot test passes unmodified. The one failure is
`TestTaskArchiveSandboxDocker` (needs a real Docker daemon), as in every
earlier run. Not run: Kubernetes; a browser check of the tier line.

### State

Tier 1 is implemented and validated offline. It has not run live and no
live run is requested. The pilot database is at migration 0046; `0047`
would run at its next panel start (adds a column defaulting to 0 and two
guards; existing tasks become tier 0). Tier 2 is not started and waits for
the owner's review of this section.

## 20D tier 1: provisional acceptance and open concerns (2026-12-13)

The owner provisionally accepted the tier-1 offline validation and had
`d4407362`, with `50fe5e8f` before it, pushed to
`feature/chatgpt-plan-provider` for independent review (remote head
verified as `d4407362`). Until that review is complete: no tier 2, no
further change, no live request, no new pilot, no added execution
permission. The concerns below are recorded for the reviewer. None is
remediated.

### C1. Traffic isolation is established on mock transport and synthetic data only

- What is shown: with one foreign exchange planted directly in the capture
  store for the same host and port, the two wrapped tools returned only
  the exchange bound to the task. The wrappers' failure paths are
  unit-tested against a fake store.
- What is not shown: the same on a store holding real captures of many
  tasks, WebSocket or streamed exchanges, rewritten exchanges, oversized
  bodies (`traffic_get` prints a blob reference for those; `traffic_blob`
  is not offered, so the reference is inert, but it is content-derived),
  or exchanges whose binding row is written late. The wrappers filter the
  store's answer after the store has searched everything: paging is by the
  unfiltered result, so a task's own exchange can sit behind foreign rows
  on a later page, and the search itself still runs over other tasks'
  bodies (`body_contains`). Nothing foreign is returned, but whether the
  task has a match on a page is not independent of foreign data.
- The isolation depends on one table, `chatgpt_plan_execution_captures`,
  being written only by the runner-validated ingest. That was reviewed in
  17D, not again here.
- **Validation mode still offers the unconfined traffic tools**
  (`planGuardedTools`, `ArtexTools`). It reaches only the loopback mock,
  so nothing leaves the machine, but any later work that takes that table
  as "what a guarded task may have" inherits the exposure. The same holds
  for `get_finding_traffic`, which no tier offers and which was not
  examined.
- The graph reads were tested against one unrelated task. Company-level
  records shared between tasks (assets, coverage figures in
  `graph_overview`) were checked for one planted address only.

### C2. A person is asked to approve an action the host will refuse

In the injection test the model asked for the GET a second time. The
request was put to a person as a new approval, the person allowed it, and
the host then refused it (the intent's dispatch journal; the single GET
claim would have refused it otherwise). The outcome is safe. The approval
was unnecessary: the host already knew the task's one GET was used. Costs:
a person decides something that cannot happen, an "allowed" record exists
for an action that never ran, and repeated prompts of this kind wear down
the attention the approval step depends on. A refusal before the approval
request (claim already taken: refuse, record, do not ask) would remove it.
This is pre-existing pilot behaviour that tier 1 makes more likely, since
the model now reads target content back. It touches the approval path, so
it belongs with 20F.

Separately, each approved GET has two rows in `intercept_pending`: the
target gate's own record (decided by `system`) and the human one. Anything
that counts "allowed" rows without the decider counts two.

### C3. The capture socket can fail without stopping anything

If the scoped ingest socket cannot be bound (seen here: a path longer than
the Unix socket limit), the panel logs one line, `[traffic] scoped ingest
unavailable`, and runs. A task then executes its GET with nothing captured:
no evidence, no lineage, and at tier 1 the traffic tools answer "no
matching traffic of this task", which a model or an operator can read as
"the request left no trace". For a mode whose later tiers rest on capture
lineage, a panel in live pilot mode should refuse to start, or a pilot
task refuse to start, without a working ingest. Not changed. Also not
examined: the socket disappearing while a panel runs.

### C4. Credentials are not excluded from what tier 1 can send to the model

Tier 1 sends ARTEX records to the model provider. On the synthetic fixture
they contain no secret. Nothing in the implementation enforces that:

- `traffic_get` returns the stored request and response of the task's own
  exchange, up to 2,500 and 4,000 characters. The capture screen
  (`capture/screen.go`, 18D) decides which request query strings and
  bodies are kept; an exchange with a cookie, bearer or custom header is
  stored incomplete. What exactly remains readable in such an exchange,
  and whether response headers (`Set-Cookie`) and response bodies (tokens
  returned by a login) are screened at all, was **not verified** in this
  work. They should be assumed readable until shown otherwise.
- Facts, findings, goals and worker output are free text written by
  agents and operators; `list_facts`, `node_detail` and
  `get_worker_output` return them as stored.
- No test plants a credential-shaped value in a record of the task and
  asserts it does not reach a model request.

On the single plain-HTTP fixture this has no effect. It is a precondition
for any target that answers with a session or a secret, that is, for 20E
and 20G, and it is the owner's data-handling decision named in
`PHASE19_CLOSEOUT.md`, section 9.

### C5. Data minimization

- Every request carries the schemas of all offered tools: 8 for the
  planner and 4 for the worker at tier 1, against 2 and 2. The size per
  request with no tool result was not measured separately; the largest
  request of the end-to-end run was 42 KB, most of it ten read results in
  one round.
- `graph_overview` returns the whole overview (coverage, counts, notes)
  whatever the model needs from it, and tool descriptions are ARTEX's
  ordinary ones, which mention tools and features a pilot task does not
  have.
- Results stay in the conversation and are sent again with every later
  request of that agent, so one large read is paid for, and disclosed,
  several times. There is no per-task cap on bytes sent to the provider,
  only on the number of requests.
- The requests use `store:false`; what the provider retains regardless is
  governed by its terms, not by ARTEX.
- Tier 1 was chosen as "what the plan lists", not from a measured need: no
  run has shown which of the eight reads a pilot workflow uses. A smaller
  tier (for example `list_goals` and `traffic_get` alone) may serve the
  same purpose.

### Also open, from the tier-1 section

A call to a tool that was not offered holds the task; SIGKILL in the
middle of a read tool is untested; residual findings R1 and R2 of 20C.

## 20D tier 1: review corrections (2026-12-13)

The owner asked for the review to be done here instead of independently.
It is a self-review (the reviewer wrote the code) of `42136528..19cd85be`
and is recorded as such; an independent review is still owed. It found no
defect that breaks a safety control and four things to correct. The owner
approved the corrections: offline, synthetic data, isolated databases,
mock transport. No live request, no pilot, no added execution permission;
the pilot database and the evidence directories were not touched.

### 1 and 2. The traffic search was filtered after the store had searched (corrected)

`traffic_search` for a pilot task called the store's own tool and dropped
foreign rows from its answer. Nothing foreign was returned, but the store
had already ordered and paged over every task's exchanges of the host:

- **A count leaked.** Which page the task's own exchange landed on
  depended on how many newer foreign exchanges matched the same URL or
  body filter. A caller could count them, for any text that also occurs in
  its own exchange.
- **The task's own exchange could be unreachable.** The default page is
  three rows, newest first. With more than three newer foreign exchanges
  on the host the first page was "no matching traffic of this task".

Now: `traffic.(*Traffic).SearchWithin` runs the same search restricted to
a given set of exchange ids, as part of the query, before ordering and
paging (ties ordered by id). The pilot's `traffic_search` no longer calls
the store's tool; it asks `SearchWithin` for the ids the runner bound to
the task's executions, with the caller's filters, and returns the same
five-field index. Without a host, a readable binding, a bound exchange or
a store, the store is not asked. `traffic_get` is unchanged. The ordinary
`traffic_search` and its query are unchanged for every other caller.

Tests:

- `traffic`: `TestSearchWithinDependsOnlyOnTheNamedExchanges`. Seven
  exchanges of a set; 360 queries (six page sizes, ten pages, URL and
  body filters) answered with the set alone, then with forty foreign
  exchanges on the same host and port (newer, older, tied timestamps,
  same URL parts and body text), then with those deleted: identical
  answers each time. The unconfined search's first page on that host is
  all foreign. Also: no ids, unknown ids, no host, another host or port,
  the id limit (5,000) and one past it, an id containing SQL.
- `server`: `TestPhase20DTrafficToolsAreConfinedToTheTask` rewritten for
  the new wrapper (the store is asked with exactly the task's ids and the
  caller's filters; a foreign row in a store answer is dropped; a store
  error passes on none of its text; the store's own search tool is never
  called).
- `server`: `TestPhase20DTier1ReadsPodman` now plants thirteen foreign
  exchanges on the target's host and port, twelve of them for the URL the
  pilot requests and with the fixture's own body text. The worker's
  search with the default page size returns the task's exchange; a search
  on the shared text with a page size of one returns it first; later
  pages are empty; an unconfined search of the host does not have it on
  its first page. Still no canary in any model request.

### 3. The source-task guard did not hold across concurrent transactions (corrected)

Migration 0047 checks "a pilot task has no source task" from two
triggers, each reading the other table. Two concurrent transactions do
not see each other's uncommitted row. **Reproduced before the fix:** with
one transaction holding an uncommitted relation, the pilot record was
accepted at once, and both committed; sixty uncoordinated pairs failed in
the first round.

Migration `0048` replaces the trigger function: both checks first take a
row lock on the task (`FOR NO KEY UPDATE`, which does not block the
key-share locks of unrelated foreign-key checks). The second transaction
waits, then reads again and is refused; after a rollback it proceeds.
0047 is not altered. This relies on READ COMMITTED, the level ARTEX uses
everywhere; under a snapshot isolation level the check would need a
different construction.

Tests (`db/chatgpt_plan_pilot_sources_test.go`): an open transaction in
each order (the second statement waits, is refused after the commit, and
exactly one row exists); a first transaction that rolls back (the second
then succeeds); sixty racing pairs with no coordination (never both rows,
always exactly one, results agree with the stored state; over three runs
either side won); sixteen concurrent relations of ordinary tasks, all
accepted.

### 4. Documentation and test cleanup (corrected)

The tier-1 section said 34 tool names are admitted at no tier; the test
checks 36. Corrected in place. The first assertion of
`TestPhase20DToolTierConfiguration` had a redundant nested condition; it
is now one check.

### Noted by the review, not changed

- The provider-side admission of a pilot task is the union of both roles'
  tools; the split by role is the tool resolver's alone. Correct and
  tested, one layer.
- The end-to-end isolation fixture is one unrelated task. The source-task
  path is covered by the database guard, not by an end-to-end attempt.
- Checked and sound: tier 0 is unchanged; start and resume pass the one
  binding function; the tier variable accepts only canonical spellings;
  the task's own captured request, as sent to the model, holds no proxy
  or capture credential; the cross-task lessons block is never attached
  to a pilot's agents; the pilot launcher sets no per-task limit.

Concerns C2 to C5 of the previous section are unchanged. C1 is narrowed:
the paging dependence is gone; the rest of it stands.

### Runs

Guarded regression, tree `19cd85be` + these changes, 2026-12-13
02:32–03:37, logs in `~/artex-pilot-19c/investigation/regress-20d-fix`.

| Step | Result |
|---|---|
| `go vet` (7 packages) | pass |
| chatgptplan, race | ok |
| **traffic, full, race** (new in this run) | ok, no race |
| agent, full; agent, full, race | ok; ok, no race |
| intercept + guard, race | ok |
| db, full; db race selection (includes the new guard tests) | ok; ok, no race |
| sandbox, Podman | 106 pass, 0 fail, 2 Kubernetes skips |
| server, full, Podman | 955 pass, 1 fail, 44 skip |
| server, full, Podman, race | 955 pass, 1 fail, 44 skip, no race |
| Frontend tests, `tsc --noEmit`, `build:static` | pass |
| Containers before and after | unchanged; the three kept pilot containers are present (inspect and logs captured first, `regress-20d-fix/preserve`) |

The one failure is `TestTaskArchiveSandboxDocker` (needs a real Docker
daemon), as in every earlier run. The server count is unchanged because
no server test was added, only rewritten or extended. Not run: Kubernetes.

The pilot database is at migration 0046; 0047 and 0048 would run at its
next panel start. Tier 2 is not started.

## 20D tier 1: safety corrections (2026-12-13)

The owner accepted the four review corrections and set the next objective:
close the remaining tier-1 safety gaps and make tier 1 a reliable
**offline** evidence-analysis workflow. Synthetic records, mock transport,
scratch databases. No live request, no pilot, no tier 2, no change to
limits, no added execution capability. Phase 20C was not reopened and no
completed validation was repeated beyond the targeted runs below.

### Essential, implemented

**1. Tier 1 is offline only, in code.** Until now "offline only" was a
statement in this document: a panel started with
`ARTEX_PLAN_PILOT_TOOL_TIER=1` would have run tier 1 against the live
endpoint.

- `planPilotLiveMaxToolTier = 0` (`server/chatgpt_plan_tools.go`): the
  highest tier released for a panel that sends live model requests.
  Raising it is the release of a tier, a code change with its own review.
- `ARTEX_PLAN_PILOT_TOOL_TIER=1` is a start-up error. A process configured
  from its environment is a real panel; it gets tier 0.
- A panel is offline only when its provider is on a test transport, a
  field nothing outside the package's tests can set. A panel that is not
  offline refuses to prepare a tier-1 task (409), refuses to start or
  resume a stored one (409, shown in the recovery view), and its tool
  resolver gives a stored tier-1 task the tier-0 tools.
- Consequence, intended: the shipped binary cannot run tier 1 at all. The
  tier-1 tests reach it through the test fixture only.

**2. Credential screen on everything a pilot task gives the model**
(`server/chatgpt_plan_redact.go`). The result of the GET (at every tier)
and of every tier-1 read is screened before the agent loop sees it, so
the model, the stored tool result, the conversation and whatever the model
writes afterwards hold the screened text. Replaced: credential headers by
name (`Cookie`, `Set-Cookie`, `Authorization`, the `*-Authenticate` pair,
and any header named for a key, token, secret, session or CSRF value),
PEM key blocks, authorization schemes with their credential, values whose
name says credential (`name=value` and JSON, quoted values keep their
quotes so JSON stays JSON), JSON Web Tokens, well-known key prefixes, and
unbroken runs of 32 or more characters. `traffic_search` keeps its
exchange ids (ARTEX's own, needed for `traffic_get`) and screens the URL.

What the review of the capture path found, with a synthetic target that
answers with twelve credential shapes plus a `Set-Cookie` header:

- **Response headers.** The capture stores the status line and three
  response headers (`Date`, `Content-Length`, `Content-Type`). The
  target's `Set-Cookie`, `X-CSRF-Token` and every other header are not
  stored, so `traffic_get` cannot return them. This answers the question
  left open in C4. A test now fails if the capture begins storing more.
- **Response body.** Stored whole: all twelve synthetic credentials are in
  the captured response. Before this change the body reached the model
  twice, through the GET's result (tier 0 included, since Phase 19) and
  through `traffic_get`.
- **An exchange whose response sets a cookie is captured as incomplete**
  (0 of 1 stored completely), as designed in 18D: it can never be finding
  proof.
- **After the change:** no synthetic credential in any model request at
  tier 0 (5 requests) or tier 1 (8 requests), none in the stored tool
  result, none in the task's graph, with the marker text and the
  non-credential fields still readable.

Limits of the screen, stated plainly: it is a set of patterns. It removes
what looks like a credential and cannot know what is one. A secret in an
unlisted shape (a short password in running prose, a custom encoding)
passes. It also over-removes: any 32-character token, and values under
names such as `author` or `input_tokens`. It reduces exposure on
synthetic and accidental data; it does not make a target that returns
secrets acceptable for a pilot.

For tier 0 the model-visible output is unchanged for a body with nothing
credential-shaped in it; the three fixture bodies used by tasks 5 to 9 and
by the tests pass through unchanged (asserted).

**3. Data minimization.** Each tier-1 read result is cut at 6,000
characters, with a line saying how much was cut. Measured on the mock
route with the same task text:

| | Tier 0 | Tier 1 |
|---|---|---|
| Tools offered (planner / worker) | 2 / 2 | 8 / 4 |
| First request, no tool result yet | 28.3 KB | 33.2 KB |
| Largest request of the run | 29.5 KB | 39.4 KB |

The tier-1 tool schemas cost about 5 KB per request. Most of every
request, at either tier, is ARTEX's ordinary planner or worker prompt.

**4. Capture failures are detected and reported.**

- **At start.** A panel in live pilot mode whose scoped capture ingest is
  not listening (the socket could not be bound, or traffic capture is not
  configured) does not enter the mode: an error line, no pilot routes.
  Before, it logged one `[traffic]` line and ran.
- **Per task.** `ChatGPTPlanPilotCapture` reads, from host records,
  whether the task's request was claimed and executed and how many
  exchanges the runner bound to it. The recovery view carries it
  (`live_capture`), and the page shows "Capture fault" when the request
  ran and nothing was captured, or the number of exchanges and how many
  are complete.
- **To the task.** `traffic_search` with nothing to return now says which
  of three things is true: the request has not completed; nothing matches;
  or "CAPTURE FAULT: this task's approved request ran, and no exchange was
  captured for it … not a sign that nothing was sent or received".
- **In the log.** When the approved request has run, an error line if no
  exchange is bound to the task.

Test fixtures now use a short data directory of their own, so the ingest
binds whatever the test is called; the earlier limit on test names is
gone.

### Deferred: operational improvements, not needed for an offline workflow

| Item | Why it can wait |
|---|---|
| The ingest socket disappearing while a panel runs | The per-task check reports the effect (a missing capture) accurately; detecting the cause earlier is monitoring |
| Refusing a duplicate GET before asking a person (C2) | Safe today; touches the approval path; belongs with 20F |
| Trimming ARTEX's prompts and tool descriptions for pilot tasks; a cap on bytes sent per task | Cost and exposure reduction with no effect offline; 85% of a request is the ordinary prompt, which is outside the pilot code |
| A smaller tier 1 chosen from measured use | Needs a run that shows which reads a workflow uses |
| Confining the traffic tools in validation mode (`ArtexTools`) | Loopback mock only; nothing leaves the machine |
| Screening at capture instead of at the tool (so the store itself holds no credential) | A data-handling decision of the owner (20G); the store is local |
| R1 (single-use authorization for limit changes), R2 (container preservation) | Unchanged; R1 is needed before any raise, R2 is procedure until 20H |
| SIGKILL in the middle of a read tool | Reads are replay-safe by class; an orderly restart is tested |

### Tests (`server/phase20d_safety_test.go`, and changes to the tier-1 tests)

| Test | Shows |
|---|---|
| `CredentialScreen` | A whole exchange with 13 synthetic credentials: none left, 15 non-credential lines kept; three JSON documents (one nested in a JSON string) still parse; 9 ordinary records, including every fixture body used so far, unchanged; a second pass changes nothing; the cut, including at a multi-byte character; the wrapper screens results and errors |
| `Tier1IsOfflineOnly` | The environment refuses tier 1. A panel with its test transport removed (and every outgoing request trapped by the test) does not prepare, start or widen a tier-1 task; tier 0 is still accepted; nothing was sent |
| `NoCaptureIngestNoPilotMode` | A data directory whose socket path cannot be bound: no pilot mode, no pilot route. The same panel with a short path: the mode comes on |
| `SecretsPodman` (tier 0, tier 1) | The synthetic target with credentials, end to end, as described above; capture state "1 exchange, 0 complete" |
| `CaptureFaultPodman` | A sandbox without traffic capture: the request runs once; the task is told "not completed yet" before it and "CAPTURE FAULT" after it; the database state and the recovery view say `missing` |
| `ToolTierConfiguration`, `Tier1ReadsPodman` | Updated: tier 1 refused from the environment; the capture state of a captured request is "1 exchange, 1 complete" |

### Runs

Targeted, not a full cycle: the guarded plan path of the server (every
test of Phases 17 to 20 and the plan and pilot tests, 90 tests) with the
Podman sandbox, plain and under the race detector, and the packages the
change rests on. Tree `6d0a4fa8` + these changes, 2026-12-13 03:54–04:33,
logs in `~/artex-pilot-19c/investigation/regress-20d-safety`.

| Step | Result |
|---|---|
| `go vet` (8 packages) | pass |
| chatgptplan, race | ok |
| db race selection | ok, no race |
| server, guarded-path selection, Podman | 86 pass, 0 fail, 4 skip |
| server, the same, race | 85 pass, 1 fail, 4 skip: **one data race, in a new test** |
| after the fix: all 13 Phase 20D tests, Podman, race | 13 pass, no race |
| Frontend tests, `tsc --noEmit` | pass |
| Containers before and after | unchanged; the three kept pilot containers are present |

The race was in `CaptureFaultPodman` itself: the test polled a variable
the mock route's handler writes. It now waits on a channel. No race was
reported in product code. The four skips are the two child-process
helpers (run by their parents, which passed, including the SIGKILL cases
with the shipped binary) and two tests that need a browser or a separate
panel process. Not run: the full server suite, sandbox, agent and traffic
suites (unchanged packages; last full run `6d0a4fa8`); `build:static`.

The pilot database is at migration 0046 and was not opened; no migration
was added by this work.

### Readiness

- **Offline tier-1 evidence analysis: ready for independent review.** The
  workflow (one approved request, captured, read back and analysed by the
  model through confined, screened, size-limited reads) is enforced as
  offline in code, isolates tasks at the store, and reports a missing
  capture as a fault.
- **Live tier 1: not ready, and locked out in code.** Releasing it needs
  the independent review, the owner's authorization, and a deliberate
  change of one constant.

Blockers that remain, in order: (1) independent review of
`42136528..` this commit, which has not happened; every review so far was
by the author; (2) the screen is heuristic, so "no credentials reach the
provider" holds for the listed shapes only, and the decision about
targets that return secrets is the owner's; (3) how a real model uses the
read tools is unknown, including how often it calls a tool it was not
offered, which holds the task; (4) R1 before any raise of the daily
limits.

Proposed next milestone: **20D tier 2, offline**: `report_finding` and
`prove_goal` through the lineage gate on the mock transport, behind the
same offline lock, so that a synthetic task can end with a verified goal
from a complete capture. The incomplete-capture case measured here (a
response that sets a cookie) is its first negative test.
