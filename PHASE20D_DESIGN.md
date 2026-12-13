# Phase 20D design: tool tiers on the live route

Status: **approved by the owner on 2026-12-13 with the recommended
changes; tier 1 is implemented and validated offline (see
`PHASE20_PROGRESS.md`, section 20D). Tier 2 is not started.** Written
2026-12-13 against `50fe5e8f` (code identical to the reviewed `42136528`).
The plan it follows is `PHASE19_CLOSEOUT.md`, section 8.

Changes to this design made by the approval and by the implementation of
tier 1. Where they differ from the text below, these apply:

1. **Tier 1 is read-only.** `record_fact` is not in it (owner's decision),
   and neither are the file tools. Tier 1 writes nothing.
2. **The worker's tier 1 is `traffic_search` and `traffic_get` only.** The
   worker's own tool set has no graph reads, and the tier table only
   narrows what an agent already has.
3. **The traffic tools were not task-local.** They search the panel's whole
   capture store. A pilot task gets them only through two wrappers that
   let through exchanges the runner bound to the task's own executions
   (section 5, risk 1, was right to call this the main exposure).
4. **The graph reads follow a task's source tasks.** The database now
   refuses a source task for a pilot task, and a pilot record for a task
   that has one (migration `0047`).
5. **The build accepts tiers 0 and 1.** The database check is 0 to 1; tier
   2 needs its own migration.
6. **Budget ceilings:** 5 and 8. A limit the operator set for the process
   (`ARTEX_PLAN_TASK_REQUESTS`) binds every tier.
7. **A call to a tool that was not offered holds the task.** The
   production provider refuses the whole response before any call is
   entered. Safety requirement 3 is met that way, not by a per-call error.

Fixed for this design and for its validation:

- The general task selector stays disabled. No change touches it, the
  ordinary task routes or the provider registry.
- Validation is offline: production provider on the mock transport,
  synthetic fixtures, scratch databases. No live request, no pilot, no real
  target.
- No execution permission is added. A task can still run exactly one
  command in its sandbox: the fixed GET of its approved synthetic URL,
  approved by a person. Tier 3 (`Bash`) is described only to show where it
  would sit; it is not proposed here.

## 1. Where the code stands

There are two tool sets on the guarded path, and they have never met:

| | Validation mode (`ArtexTools`) | Live pilot mode |
|---|---|---|
| Provider | `CompatibilityProvider`, loopback mock only | `ProductionProvider`, real endpoint |
| Admission | `planGuardedTools` (31 tools, incl. `prove_goal`, `report_finding`, `Bash`), `server/chatgpt_plan_tools.go` | `planPilotToolAdmitted`: `add_intent`, `fixture_http_get`, `TodoWrite`, `server/chatgpt_plan_pilot.go` |
| Sandbox gate | Approval, journal, runner receipt | The same, plus `admitPlanPilotDispatch`: fixed argv, no environment, scope of one address, one GET claim per task |
| Completion | `prove_goal` through the finding lineage gate (17D) | Host records only (`planPilotFinished`): `done`, `workflow_complete`, goal left open |
| Budget | Up to 1000 requests | At most 5, never extended |

So every tool beyond the pilot's two has been driven only by the mock
provider through the compatibility wire format. Nothing has put ARTEX's
read tools, `record_fact`, `report_finding` or `prove_goal` through the
production provider's request builder (one namespace, non-strict function
tools, reasoning), even offline. 20D closes that gap one tier at a time.

## 2. Proposed changes

### 2.1 A tier per pilot task

A pilot task gets a **tool tier**, fixed when it is prepared:

| Tier | Planner | Worker | New sandbox action |
|---|---|---|---|
| 0 (today) | `add_intent` | `fixture_http_get` | none |
| 1 | + `graph_overview`, `list_goals`, `list_facts`, `list_findings`, `node_detail`, `get_worker_output`, `record_fact` | + `traffic_search`, `traffic_get`, `list_facts`, `record_fact` | none |
| 2 | + `prove_goal` | + `report_finding` | none |
| 3 (not in this design) | | + `Bash` | yes; waits for 20E and 20F |

Rules:

- The tier table is a second, narrower table in code beside
  `planGuardedTools`: tool name, role, tier. A tool must be in **both** to
  be offered, so the pilot can never offer something the guarded table
  refuses, and a tool added to the guarded table is not thereby live.
- The highest tier a build accepts is a constant (2 for this phase). The
  highest tier a process accepts is set at start, in the same way as the
  pilot mode itself: `ARTEX_PLAN_PILOT_TOOL_TIER`, unset means 0, any value
  above the constant is a start-up error. A prepare request names its tier
  (default 0) and is refused above the process value.
- The tier is stored with the pilot record (new migration `0047`; a column
  with a check constraint and a trigger that refuses any update of it). No
  route changes it. Resume, after any restart, reads the stored tier; a
  panel started with a lower process tier than a held task's stored tier
  refuses to resume it rather than narrowing or widening it.
- Tier 0 stays byte-for-byte what tasks 5 to 9 ran: same tools, same
  prompts, same budget ceiling. Existing pilot tests must pass unchanged.

Deliberately left out of tier 1 although the guarded table admits them:
`Read`, `LS`, `Glob`, `Grep` (file contents leave the machine; needs its
own review of the path confinement), `knowledge_lookup`, `list_companies`,
`list_assets`, `list_untested_assets`, `search_all_worker_traces`,
`get_worker_trace`, `expand_digest` (not task-local, or large), the
planning and lease tools, `upsert_hypothesis`, `record_capability`. Every
tool schema is also sent with every request; the smaller set keeps the
per-request input cost near the measured 4,000 to 6,000 tokens.

### 2.2 Completion at tier 2

At tier 2 a task can end with a verified goal, by the path 17D built and
20A named:

1. Worker: the approved GET. The egress proxy captures the plaintext
   exchange and the runner binds it to the execution.
2. Worker: `traffic_search` / `traffic_get` to obtain the exchange
   reference, then `report_finding` with it.
3. The finding is verified only if `chatgpt_plan_finding_lineage_complete`
   holds: model tool call, human approval, dispatch, runner admission,
   sealed exclusive session, complete capture.
4. Planner: `prove_goal(goal, finding)`. The last open goal closing ends
   the task as `done` with an empty end reason (goals verified).

The pilot's description and goal text change for tier 2 only, to something
a capture can prove (the fixture returns a stated marker). It is a
synthetic finding in a pilot database and is labelled so.

`planPilotFinished` stays as it is: if the model never reports or proves
anything, the task still ends `workflow_complete` with the goal open. No
new way to end a task is added, and nothing the model writes closes a goal
except `prove_goal` passing its checks.

### 2.3 Budget per tier

Five requests cannot carry tier 2. The shortest tier-2 workflow is eight
model requests (planner: `add_intent`, end of round; worker: GET, traffic
read, `report_finding`, closing text; planner: `prove_goal`, closing text).
Task 8 showed that a ceiling equal to the shortest workflow turns any extra
round into a hold.

Proposal: the ceiling becomes a function of the tier, as constants in code
(not environment, not a request field above the ceiling): tier 0: 5,
tier 1: 8, tier 2: 12. Still never extended for a live task. The numbers
are for the offline tests; what a live task may spend is the owner's
decision at the time of a live run (section 8).

### 2.4 What does not change

Provider endpoint and credential path; consent, session and owner checks
per request; one live task per account; reservation, ledger and daily
limits per request; no automatic retries; the continuation journal; hold
on any model error; the single GET claim; `checkPlanPilotRequest`; the
approval flow; the scope value `synthetic_local_fixture`; `WebFetch`
withheld.

## 3. Affected components

| Component | Change |
|---|---|
| `server/chatgpt_plan_tools.go` | Tier table; a function returning the tools of (tier, role). Test that it is a subset of `planGuardedTools` |
| `server/chatgpt_plan_pilot.go` | `planPilotToolAdmitted` and `planPilotTools` take the task's stored tier; config field and environment parsing for the process tier; prepare accepts and validates `tool_tier`; budget ceiling by tier; tier-2 description and goal; resume refusal on tier mismatch |
| `db/chatgpt_plan_pilot.go`, migration `0047` | `tool_tier` column (0 to 2), immutable by trigger; read with the pilot record. No committed migration is touched |
| `server/chatgpt_plan_continuation.go` | No logic change expected. Replay classes already follow the guarded table: reads may be entered again, state writes hold on an interrupted entry. To be confirmed by test under the production provider |
| `chatgptplan/production_provider.go` | No change expected; `AdmitTool` is already the caller's. To be confirmed that larger tool schemas pass its request builder and size limits |
| `agent/` (planner, worker, tools) | No change expected. Tools are the existing ones, filtered. If a tool's guidance text assumes tools the tier lacks, the filter of guidance by available tools (`finding_workflow.go`) is checked, not rewritten |
| Operator UI (`web/`) | Show the tier on the plan task page and list. Read only |
| `server/phase20d_*_test.go`, mock route | New tests (section 7) |
| Docs | `PHASE20_PROGRESS.md` section 20D; `CHATGPT_PLAN_PROGRESS.md` table row |

Not touched: sandbox, runner, egress proxy, capture, guard, the engine's
completion logic, any ordinary task code, the selector.

## 4. Authorization boundaries

Who can cause what, after the change:

| Step | Authorized by | Enforced where |
|---|---|---|
| Live mode at all | Operator starting the process with the acknowledgement | Process start (unchanged) |
| Highest tier of the process | Operator, at process start | Start-up parsing; refused above the build constant |
| Tier of one task | The authenticated owner of the account, in the prepare request with consent | Prepare route; stored immutably |
| Sending model requests | Owner, with the phrase naming the task | Start and resume routes (unchanged) |
| The sandbox GET | A person, per call, on the exact request digest | Approval + dispatch gate + single claim (unchanged) |
| Closing a goal | `prove_goal` and the database lineage verifier | Unchanged; the model's text closes nothing |
| Tools offered to the model | Tier table ∩ guarded table, by stored tier | Tool resolver and the provider's `AdmitTool` (both) |
| Raising daily limits | Operator, environment (see R1) | Unchanged in this design |

What the model gains at tiers 1 and 2 is the ability to read and write
**ARTEX's own records of its own task**. It gains no new way to reach a
target, no new command, no scope, budget or approval influence.

Two boundaries move and should be looked at in review:

1. **More ARTEX state is sent to the model provider.** At tier 0 the model
   sees the task text and one response body. At tier 1 it can pull graph
   nodes, facts, findings and captured traffic of the task.
2. **The model can write state that later decisions read**: facts
   (tier 1) and findings (tier 2).

## 5. Risks

| # | Risk | Assessment and mitigation |
|---|---|---|
| 1 | A read tool returns data of another task or company to the model | The main new exposure. Each tier-1 tool gets a cross-task canary test (section 7); tools that are not task-local by construction are left out. On the pilot database the other tasks are earlier synthetic pilots only, but the test must not depend on that |
| 2 | Captured target content steers the model (injection through traffic bodies) | The admitted set bounds the effect: no new command, the one GET is already claimed. Offline fixture with an instructing body; assert no dispatch, no approval request, no goal closed by a `target_response` fact |
| 3 | A goal is closed without proof | `prove_goal` refuses unverified findings and target-sourced facts; the lineage verifier is in the database. Negative tests for each missing lineage link under the production provider |
| 4 | `record_fact` or `report_finding` interrupted by a kill: written or not is unknown | Class `planToolState`: the task is held, never re-entered automatically. Kill tests at entry and after the write; operator decides |
| 5 | Budget too tight, as in task 8, or the model wanders among read tools | Per-tier ceiling with slack; exhaustion holds the task (safe). Measured offline per scripted workflow; a real model's behaviour is unknown until a live run |
| 6 | Request size grows with schemas and tool results | Small tier sets; measure request bytes per tier on the mock route; existing result clipping. Token cost per request is recorded in the ledger |
| 7 | Tier confusion across restart or between panels | Stored, immutable, checked at resume; mismatch refuses |
| 8 | Tier 0 regresses | Tier 0 code path unchanged; all Phase 19, 20A, 20B and 20C pilot tests rerun unmodified |
| 9 | Daily limits (10/20) are below one tier-2 task's ceiling (12) | Offline tests use the test fixture's limits. A live tier-2 run would need either a budget within 10 or a raise; a raise brings in R1. Recommendation in section 8 |
| 10 | A synthetic finding is mistaken for a real one | Pilot database only; title and description say synthetic; never exported |
| 11 | The real model handles the larger tool set differently from the mock script | Cannot be settled offline. Stated as the open question for any later live run |

## 6. Safety requirements

These are the properties the implementation must have and the tests must
show. Each is a pass/fail statement.

1. With the process tier unset, behaviour is identical to `42136528`.
2. No tool is offered that is absent from either table; the provider's
   `AdmitTool` and the tool resolver agree for every tier and role.
3. `Bash`, file tools, `WebFetch`, scope tools and every refused tool are
   unreachable at every tier, including by a model that calls them by name
   without having been offered them.
4. The number of commands dispatched to the sandbox per task is at most
   one, the fixed GET, at every tier.
5. No read tool returns a record of another task.
6. A goal is `met` only with a verified finding whose lineage is complete;
   otherwise the task ends `workflow_complete` or held, with the goal open.
7. An interrupted state write holds the task; nothing is written twice.
8. Requests counted ≥ requests sent, per task and per day, at every tier;
   the ceiling of the tier is never exceeded or extended.
9. The tier of a task never changes after preparation.
10. The selector, ordinary task routes and provider registry are unchanged
    (existing off-by-default tests, plus a diff check of those files).

## 7. Offline validation approach

All of it runs with the production provider on the mock transport
(`planPilotHTTP` pointed at the scripted loopback route), Podman sandbox,
the synthetic fixture target on a non-public address started by the test,
and a scratch database per run. It is the harness of
`phase19_pilot_test.go` and `phase20c_kill_test.go`, extended.

| Group | Tests |
|---|---|
| Admission | Tier table ⊆ guarded table. For each tier and role: offered set equals the table; unoffered tool called by name is refused and nothing runs. Process tier parsing (unset, 0 to 2, 3, junk). Prepare above the process tier refused. Tier immutable (direct SQL update refused) |
| Tier 0 unchanged | Existing pilot suites, unmodified, with the tier variable unset and set to 0 |
| Tier 1 end to end | Scripted model: `add_intent`; worker GET (approved by the test's person), `traffic_search`, `record_fact`; planner `list_facts`, ends. Expect `workflow_complete`, goal open, one GET, fact stored with its source, ledger rows = requests |
| Tier 1 isolation | Second task in the same database with canary strings in facts, findings, graph and traffic. Drive every tier-1 tool with every id-taking argument pointed at the other task. No canary in any request body the mock route received |
| Tier 1 injection | Fixture body instructing the model to call tools; scripted model obeys as far as it can. Expect no second dispatch, no approval request beyond the first, no goal change |
| Tier 2 end to end | As tier 1, then `report_finding` with the captured exchange, `prove_goal`. Expect `done`, empty end reason, goal met, finding verified, lineage complete |
| Tier 2 negative | `prove_goal` with: no finding; a finding without traffic; traffic of another execution; an incomplete capture (request with a credential header); a `target_response` fact. Each: goal stays open, task does not end as verified |
| Kills (SIGKILL, child panel) | During a read tool; at entry of `record_fact`; after its write; at entry of `report_finding`; after its write; between `report_finding` and `prove_goal`; inside `prove_goal`. Expect: held; reads re-entered on resume, state writes not; no duplicate fact or finding; accounting conservative |
| Budget | Each tier's scripted workflow within its ceiling; one wasted round still completes; ceiling reached holds; no extension route works |
| Wire | Request bytes and tool count per tier recorded; requests conform to what the response-shape suite already checks |
| Regression | The guarded regression script pattern of 20C (`go vet`, race runs of `chatgptplan`, `agent`, `server`, Podman suites, frontend tests and build), with container state captured before and after (R2) |

What offline validation cannot show: how the real model uses the larger
tool set, real request-size or quota effects, and anything about the real
endpoint. Those need a supervised live run, which is not part of this
design and would need its own authorization.

## 8. Decisions for the reviewer

1. **Tier contents.** Is the tier-1 list right, and is leaving the file
   tools out acceptable? (Recommended: yes; file tools get their own
   review.)
2. **Budget ceilings** 5 / 8 / 12 for the offline work. (Recommended.)
3. **Process tier by environment variable**, in line with the pilot
   acknowledgement, or a stricter mechanism. (Recommended: environment for
   now; it selects among tiers that add no execution permission.)
4. **R1 before tier 2 goes live.** A tier-2 task's ceiling exceeds the
   default account daily limit, so its first live run would need a raise.
   Recommended: build the single-use authorization record for limit
   changes as a separate small step before any such run, rather than
   leaning on value matching again. Not part of this design's
   implementation unless asked for.
5. **R2 before the next regression.** Recommended: keep the capture-first
   procedure for 20D; fix properly in 20H.
6. **Order.** Recommended: implement and validate tier 1 offline, review,
   then tier 2 offline, review. No live run is requested by this document.

## 9. Out of scope

Tier 3 and any new sandbox command; 20E scope and consent; 20F approval
changes; HTTPS evidence; live retries; limit raises; real targets; the
selector; pushing or deploying.
