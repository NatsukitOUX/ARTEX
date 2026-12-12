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
