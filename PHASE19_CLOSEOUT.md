# Phase 19 closeout and Phase 20 plan

Branch `feature/chatgpt-plan-provider`, 2026-12-12. Evidence and detail are in
`PHASE19_VALIDATION.md` (sections 1 to 11); this document is the summary, the
closing state and the plan. Nothing here was pushed.

## 1. Result

ARTEX ran one bounded task end to end on the live ChatGPT Plan route: planner
request, intent, worker tool call, human approval, sandboxed GET through the
scoped proxy, tool result read by the model, completion. The task (id 6) ended
as `done` after five model requests with no hold.

This is a result about the route and the bounded workflow. It is not a result
about security testing: the target was a synthetic file on the owner's
machine, two tools were available, and no goal was proven.

## 2. The four live runs

| Run | Task | Code | Budget | Requests sent | Approved GET | End |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 1 | `5851f5f3` | 3 | 1 | none | held: HTTP 200 refused as `unexpected_content_type` |
| 2 | 4 | `43fb179d` | 3 | 3 | 1, by the owner | held: budget 3 of 3, worker never read the result |
| 3 | 5 | `3bf27cbf` | 5 | 5 | 1, by the owner | held: budget 5 of 5, after the planner's text-only answer was retried |
| 4 | 6 | `719b8e3b` | 5 | 5 | 1, by the owner | **done**, host records support it |

14 live model requests in total. Task ids 2 and 3 were never created (the id
sequence advanced). Checked after shutdown: tasks 1, 4 and 5 are held with
their original reasons, task 6 is done, one dispatch each for 4, 5 and 6 and
none for 1.

The cause of run 1's refusal is still not proven. The first-event size limit
(4096 bytes, now 2 MiB) is the only relevant change before run 2 and the
refusal never recurred, but the response of run 1 was not kept.

## 3. Evidence kept

All under `~/artex-pilot-19c` (mode 0700, outside the repository):

- `evidence/task6/`: 39 files with `MANIFEST.sha256`. Database dump of the
  pilot database without the credential rows; per-table CSV of task 6 (model
  requests and responses, tool calls, GET claim, run authorization, budget,
  runner admission, sandbox dispatch, execution session, activity with the
  completion reason, approval 6 in `intercept_pending`); credential metadata
  without tokens; the panel log of the run; target access log; egress audit;
  prepare response; both transcripts; `artex-worker-6` inspect and logs;
  binary revision and checksums.
- `logs/`, `logs/run1/`, `logs/run3/`: logs of every run; target logs per
  task.
- `data/tasks/{1,4,5,6}`, `data/egress-audit/{1,4,5,6}`.
- Database `artex_pilot19c` on the test PostgreSQL (kept, not dropped).
- `backup/`: the dump of the real database from before the first pilot. The
  real database was never migrated or written.
- `investigation/`: attribution of the stray GET of run 3 (the owner's
  browser), and the logs of the last regression.

Lost: the exited containers `artex-worker-4` and `artex-worker-5`, removed by
the Podman test suites during the regression. Nothing else was in them.

## 4. What is verified, and how

### Verified on the live route

Small sample: four runs, one model (`gpt-5.6-luna`), one account, tasks under
two minutes.

- OAuth access token accepted with the two plan scopes; refresh through the
  token endpoint (between runs, not during a task).
- Request shape: `instructions`, full history in `input`, namespaced function
  tools, `store:false`, `stream:true`. Accepted 13 times.
- Stream parsing to `response.completed`, with usage recorded per request.
- Encrypted reasoning items replayed before a tool call and accepted.
- Tool calls and their results: `add_intent` (a state write) and
  `fixture_http_get` (a sandbox action). The model reported the tool result
  correctly twice.
- Planner and worker sharing one account with overlapping requests.
- Human approval: the call waited, with no timeout, until the owner allowed
  it; nothing ran before.
- One-GET claim, runner admission, sandbox dispatch, scoped egress (allow for
  the target only), audit line, exactly one request at the target per task.
- Budget stop at 3 and at 5; a request that would exceed it was never sent.
- A failed model request holds the task and is not retried (run 1).
- Workflow completion from host records (run 4).
- ARTEX's ordinary planner and worker system prompts were answered without a
  refusal.

### Verified with the mock model only

- 401 with one refresh and resend; 429 and the `subscription_sharing_*`
  codes; stream failures after the first event; `response.incomplete`;
  model refusal; undeclared or foreign tools.
- Restart recovery at every checkpoint, the continuation journal, operator
  resume and retry, consent renewal and revocation.
- ARTEX's own planner and worker tools through the admission table
  (`prove_goal`, `report_finding`, `record_fact`, graph and traffic reads,
  `Bash` through the sandbox).
- Scoped capture and finding lineage.
- Several tool calls in one response; a second GET refused; a request to
  another URL refused.
- A denied approval.
- The shipped binary with the embedded UI.

### Not tested anywhere, or not built

- A live task across a panel restart. Today a live task has no provider after
  a restart and stays stopped.
- Token refresh in the middle of a live task, live rate limits, live quota
  exhaustion, 503 with backoff (held instead).
- Long conversations, compaction and context growth on the plan route.
- Any real tool beyond the two pilot tools on the live route.
- HTTPS evidence; requests with credentials as evidence; Kubernetes.
- Goal decomposition, chat, side questions, retest and reporting on the
  guarded path.
- Per-account and per-day request limits; reading the subscription's quota.
- The full server suite under the race detector; the frontend suites (this
  phase).

## 5. "Goal met" against an open goal

Three things disagree in the record of task 6:

| Source | Says | What it is |
| --- | --- | --- |
| Planner, request 5 | "Goal #16 is met" | Model text. The pilot planner has no `prove_goal`; it cannot change a goal. |
| Engine log | `judged all goals met: "Pilot workflow finished … No goal was proven"` | `Planner.Plan` returns one boolean, `met`, and the engine has one branch for it (`server/engine.go`, the planner loop): log that line, set `done`, cancel workers with `AbortGoalMet`. The pilot's host check returns through the same boolean. |
| Database | goal 16 `open`, no finding, task `done` | The truth: the workflow ended; nothing was verified. |

The stored reason is correct, but the status, the log prefix and the cancel
cause are those of a verified completion, and `tasks.end_reason` is empty.
A reader of the task list sees `done` and nothing else.

Recommended correction (not implemented; it touches the engine and the UI):

1. `Plan` returns an outcome, not a boolean: continue, goals verified, or
   workflow complete. Goals verified stays what it is today (no open goal
   after `prove_goal` with its evidence checks).
2. For workflow complete the engine sets `done` with
   `tasks.end_reason='workflow_complete'` (the column exists and already
   carries `budget`), logs `workflow complete, goals not verified`, and
   cancels with its own cause instead of `AbortGoalMet`.
3. The task list and task page show that end reason next to `done`
   ("finished, goal not verified") and keep the goal visibly open.
4. A planner's statement about a goal is displayed as model text. Only
   `prove_goal` through the lineage gate closes a goal; on the guarded path
   a planner without that tool is told so in its instructions.
5. Test: a pilot that finishes has `end_reason='workflow_complete'`, an open
   goal and no `goal_met` cause; a mock guarded task that proves its goal has
   an empty end reason and a met goal.

## 6. State after shutdown

Stopped with SIGTERM, each by its process id: pilot panel (logged
`shutting down`), runner (`shutting down`), synthetic target. Container
`artex-worker-6` stopped and kept as exited. Ports 8787, 18789 and 18080 are
closed. The test PostgreSQL container is running and was not touched; the
owner's compose containers were not touched. The ordinary task selector was
never enabled.

## 7. What stands between this and ARTEX's normal planner and worker

In order of weight:

1. **Completion and proof.** A real task ends when goals are proven, and proof
   needs captured evidence with complete lineage. Real targets are HTTPS, and
   requests with credentials are captured incomplete; neither can be proof
   today. Without this a plan-backed task can work but cannot finish
   truthfully.
2. **Scope and consent.** The database accepts one authorization scope,
   `synthetic_local_fixture`, and guarded tasks are created only by the
   validation and pilot routes, for non-public addresses. There is no consent
   record for a target a human authorized.
3. **Durability of a live task.** One live task per panel process, no provider
   after a restart, no live resume or retry. The durable path exists and is
   tested, but only with the mock.
4. **Tools.** The live route has run two tools. The admission table covers
   ARTEX's core planner and worker tools with the mock; shells, file writes,
   browser, web fetch and search, MCP, skills and custom tools are refused.
5. **Budget and quota.** A request costs about 4,000 to 6,000 input tokens
   before any work, the pilot ceiling is 5, and a real task needs hundreds.
   There is a per-task count and nothing per account or per day, and the
   subscription's own limit is not read. Live limit behaviour is unknown.
6. **Live failure handling.** Every failure path is mock-tested from
   documentation. None has been seen live except the refused 200 of run 1.
7. **Other agents.** Goal decomposition, chat, side questions, retest and
   reporting are outside the guarded path.
8. **Terms.** Whether this use of plan-based access is permitted is the
   owner's decision and has to be re-read before any wider use.
9. **Operations.** The test suites delete worker containers on the shared
   Podman socket; the pilot launchers live outside the repository; the
   machine has little memory to spare while a regression runs.

## 8. Phase 20 plan

Rule for the whole phase: the selector stays off, targets stay synthetic or
non-public, every sandbox action is approved by a human, and each step is
proven with the mock before one supervised live run that the owner
authorizes. A step that fails its live run stops the phase until understood.

### Priority 0: make what exists truthful and durable

**20A. Completion semantics.** Section 5, items 1 to 5. Small, mock only. Do
first: every later run reports through it.

**20B. Durable live execution.**
- Rebind the production provider to a live task after a restart, only for the
  process that owns the task, only with consent still valid, and only through
  the continuation journal.
- Operator resume and retry for a live task, using the existing audited
  routes.
- A pending approval that survives a restart is shown again, never decided
  automatically.
- More than one task per process, with one in flight per account.
- Tests: the Phase 17 restart harness run with the production provider on a
  mock transport, at every checkpoint. Then one supervised live run with a
  planned restart while the approval is pending.

**20C. Live failure conformance and limits.**
- Record, per live response, the sequence of event types and sizes (no
  content, no headers) and build a conformance suite from it, so the mock
  stops being written from documentation alone.
- Bounded backoff for 503; hold, not retry, for quota.
- Per-account and per-day request limits beside the per-task one, checked
  before a request is sent.
- A usage ledger the owner can read.
- Live: only what occurs naturally; failures are not provoked against the
  real endpoint.

### Priority 1: widen what an agent may do, one tier at a time

**20D. Tool tiers on the live route.** Each tier: admission class and tests
with the mock, then one supervised live run on the synthetic target.
1. Read-only state: graph, facts, traffic reads, `record_fact`.
2. `prove_goal` and `report_finding` through the lineage gate, on plaintext
   HTTP, so a task can end with a verified goal.
3. `Bash` through the sandbox dispatch, each command approved by a human with
   the exact command shown, scope unchanged.

Not in Phase 20: `shell_*`, file writes outside the task workspace, browser,
`WebFetch`, `WebSearch`, MCP, skills, custom tools, `kill_work`,
`steer_work`.

**20E. Scope and consent beyond the fixture.**
- A new authorization scope value in a new migration (0045 or later; no
  committed migration is changed).
- A consent record naming hosts or CIDRs, duration, tools and budget, bound
  to owner, session and account, revocable.
- Non-public addresses only in Phase 20; resolution pinned at consent; a
  scope change holds the task.
- The pilot route becomes this route with the smallest scope.

**20F. Human approval.**
- Decide approvals on the recovery page, with the request digest and the
  target shown.
- A deny path exercised live once.
- Approval expiry that denies, never allows.
- No rule, setting or mode on the guarded path that approves automatically.

### Priority 2: evidence and operations

**20G. Evidence for real targets (design first, then code).**
- HTTPS: per-task CA inside the task's egress proxy, trusted only by that
  sandbox.
- Requests with credentials: keyed digests, or stored headers under a
  retention rule. This is a data-handling decision for the owner.

**20H. Operations.**
- Test suites that do not touch containers outside their own label or socket.
- Pilot launchers and the preflight in the repository under `scripts/`,
  without secrets.
- The full server suite under the race detector, and the frontend suites,
  in the regression.

### Order and exit

20A, 20B, 20C, then 20D tier 1 and 2, 20E, 20F, 20D tier 3, 20G, 20H
alongside. Phase 20 is complete when a plan-backed guarded task can, on a
non-public target the owner consented to: survive a restart, use the core
planner and worker tools with every sandbox action approved, stop on its
limits, and end either with a verified goal or with a stated reason why not.

The selector decision comes after that, with the terms re-read.

## 9. Decisions that are the owner's

1. Authorization for each supervised live run in Phase 20 (one per step).
2. The request limits per day and per account.
3. Whether credentials may be stored as evidence, and in what form.
4. The terms question before anything beyond synthetic targets.
5. Whether to push this branch; it exists only on this machine.
