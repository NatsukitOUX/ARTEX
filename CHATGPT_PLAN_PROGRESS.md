# ChatGPT Plan integration: progress and remaining work

Branch `feature/chatgpt-plan-provider`. This document summarizes the phase
reports (`PHASE4_VALIDATION.md` … `PHASE18_VALIDATION.md`); those remain the
evidence. Where the two disagree, the phase report for the phase in question
is right.

## Short answer

ARTEX can sign in to a ChatGPT account, list its models and send one fixed
harmless prompt. Separately, the shipped ARTEX binary can run a complete
guarded task (planner, worker, human approval, sandbox, scoped capture,
finding, proof, restart recovery, operator retry, consent renewal, model
request budget) with ARTEX's own core planner and worker tools **against a
mock model**. Since Phase 19 a production provider for the real endpoint exists, behind
a start-time switch that allows one supervised task with three model requests
against a synthetic target. **Four supervised live runs followed
(2026-12-11 and 12): the first was refused before the response was read, the
fourth completed the whole bounded cycle (planner, worker, human approval,
sandboxed GET, result, completion) in five model requests.** See
`PHASE19_CLOSEOUT.md` for what that verifies, what is still mock-only, and
the Phase 20 plan. Guarded tasks
can still be created only for synthetic targets. The provider is hidden from
the task selector and should stay hidden.

## What exists, by phase

| Phase | Commit(s) | What it added | Evidence type |
| --- | --- | --- | --- |
| 1 | `891905cb` | ChatGPT Plan OAuth connection (PKCE, token storage encrypted at rest, revoke) | Unit tests; the sign-in used for the Phase 2 live request |
| 2 | `3b6092e9`, `0c8aebae` | Model catalog (`GET /v1/models`) and a standalone Responses test | **Live**: one consented `Say exactly OK.` request |
| 3 | `0759c902` | Local OAuth model profiles, kept out of `llm_profiles`, selectors and failover | Unit tests |
| 4 | `ae41e428` | Controlled local validation of egress, approval, scope controls | Synthetic fixtures |
| 5 | `894ce71c` | Feasibility: dedicated Responses provider chosen over Codex app-server | Document review |
| 6 | `1e5fcb57` | `chatgptplan.CompatibilityProvider` prototype: Norma request → plan request shape, fail closed | Mock |
| 7 | `9bbbff3e` | Durable per-run authorization (consent, owner, session); sequential tool-call streams | Mock |
| 8 | `a0be03d7` | Norma output-cap incompatibility resolved for the mock contract | Mock |
| 9 | `3010d07b` | Real `Engine.Run`, `Planner.Plan`, `Worker.Execute` driven by the adapter | Mock model, real engine |
| 10 | `73bc1b71` | Run bound to exactly one task; approval lifecycle | Mock; full chain did not pass |
| 11 | `9b1b71b6` | Rootless Podman worker tmpfs fix, isolation unchanged | Real Podman |
| 12–14 | `baafe76a`, `319b1c75`, `95284b01` | Recording-chain investigation; upstream TLS verification; design B chosen | Probes and design |
| 15 | `8c97dd1a` | Task proxy captures plaintext HTTP and submits it to an authenticated central ingress | Real Podman, synthetic target |
| 16 | `2c7635f7` | One complete mock-model task through every component; pre-dispatch action journal | Mock model, real everything else |
| 17A–C | `df09b2cd`, `2f9657e2`, `5007af5d` | Recovery holds, operator assessments, durable runner execution receipts, immutable task identity, verification gate | Real processes |
| 17D | `a34fdba7` | Captures bound to runner executions; finding gate opens only on full lineage | Real Podman |
| 17E | `b73e79cc` | Durable continuation journal; six panel-restart checkpoints | Re-executed test binary |
| 17F | `2f2987ae` | Authenticated operator resume and retry; operator page | Re-executed test binary; page not in a browser |
| 18A | `a0845d4b` | Guarded workflow in the shipped `cmd/artex` (validation mode); operator page validated in a browser; consent renewal; journal guard; fail-closed call-less dispatch | Shipped binary, embedded production UI, mock model |
| 18B | `46007358` | Owner's list of guarded tasks on the recovery page | Shipped binary, browser |
| 18C | `86febc38` | Tool admission table; ARTEX's own planner and worker tools on the guarded path; `WebFetch` withheld | Shipped binary, Podman, mock model |
| 18D | `aa5537d5` | Screened query strings and form/JSON bodies kept in scoped evidence | Real Podman, runner, proxy container |
| 18E | `9533099b` | Per-task model request budget with a hard stop; owner extension | Shipped binary, Podman, browser, mock model |
| 18F | `e6b243f9` | `WebFetch` withheld from every guarded task; approved out-of-scope `Bash` shown to reach nothing | Shipped binary, Podman, mock model |
| 19 | `c34e3362` | `chatgptplan.ProductionProvider` (fixed official endpoint, OAuth token only, reasoning round trip); plan live pilot mode (one task, three requests, synthetic target, confirmed start); hold on model error | Mock only: provider unit tests, real engine with Podman, shipped binary for the switch. No live request |
| 19 hardening | `7c7f8390` | Pilot task record and single GET claim (migration 0044); pilot tool takes only the approved URL; gate at the sandbox dispatch; admission trigger | Database, dispatch-level, Podman end to end, shipped binary. No live request |
| 19C | `14df6e4a` | First supervised live request (one of three, failed: HTTP 200 refused as `unexpected_content_type`, task held, no tool, target not contacted); refused 200 responses now classified in the log and the hold reason; first event of a headerless stream no longer limited to 4096 bytes | **Live**: one request. Diagnostics: offline, real engine with Podman |
| 19C follow-up | `910afb2d` | Stream failures after the content-type check tested (no code change needed); the 73 token failures and a later hang of the full server suite with the Podman variables traced to two leftovers of the shipped-binary tests in the shared test database (admin password, global `Bash` approval rule), both removed by a test-only cleanup; second pilot preparation procedure and GO for preparing it (`PHASE19_VALIDATION.md` section 7). No live request, no new task |
| 19C second run | `4e827eb1` | Second supervised live run, task 4: three of three model requests accepted (HTTP 200, valid streams), `add_intent` completed, `fixture_http_get` to the synthetic target waiting for the owner's approval; nothing executed, target not contacted. Budget used up, so closing the loop needs a budget of 4 or more. `PHASE19_VALIDATION.md` section 8. |
| 19C third run | `3bf27cbf` | Pilot budget ceiling raised to 5 (default 3); guarded holds get their own pause cause (`15dc73aa`). Third live run, task 5: five of five requests accepted, GET approved by the owner and run once, the worker reported the body from the tool result, the planner judged the goal met; the task then stopped on the budget because a planner answer without a tool is retried. One later GET in the target log is not explained by any ARTEX record. `PHASE19_VALIDATION.md` section 9. |
| 19C fourth run | `719b8e3b` | A pilot whose approved GET is delivered, whose intent is done and whose planner adds no work now finishes (`5acfdc89`), with a recorded reason that no goal was proven (`2ef8cc9e`). Full server suite with Podman 924 pass / 0 fail; sandbox Podman suite 106 pass. Fourth live run, task 6, budget 5: five requests accepted, one approved GET, body reported, task **done** without a hold; host records support it. The stray GET of the third run was the owner's browser. `PHASE19_VALIDATION.md` sections 10 and 11. |
| 19 closeout | `9086d1d2` | Task 6 evidence captured, pilot processes stopped, four-run history verified. `PHASE19_CLOSEOUT.md`: live-verified against mock-only against untested, the "goal met" wording against the open goal with a recommended correction, blockers, Phase 20 plan. |
| 20A | `07eaa0e7` | Truthful completion: `Plan` returns `continue`, `goals_verified` or `workflow_complete`; a workflow completion is `done` with `end_reason=workflow_complete`, its own log line and cancel cause, no goal closed, recorded once; the task API and UI show verified, workflow-only and held apart. No migration. Mock only. `PHASE20_PROGRESS.md`. |
| 20B | `4f8c3135` | Durable live execution, mock only: the owner's resume decision, with the task's confirmation phrase, rebinds the production provider after a restart; a pending approval survives an orderly restart and is never decided automatically; a prepared task can be started after a restart; one live task in flight per account replaces one task per process; retry and budget extension of a live task stay refused. `PHASE20_PROGRESS.md`. |
| 20B live | task 7 | Supervised live restart run on binaries from `3c5d68d9`: 3 requests, SIGTERM while the GET waited for approval, restart, confirmed resume on the same approval request, owner approval, one GET, `done` with `end_reason=workflow_complete` in 5 of 5 requests. Goal open, no findings. Evidence in `~/artex-pilot-19c/evidence/task7`. |
| 20C | `2e4bf463` | Mock only. Configurable limits (5 per task, 10 per account per day, 20 system-wide per day, one active task per account) enforced atomically from a durable usage ledger (migration 0045) that outlives its tasks; usage route and UI block; content-free response shapes and a conformance suite built from the preserved live runs; 503 backoff implemented and tested behind a test-only switch, off for live requests; account admission lock across panels; expired access token refreshed at start and resume, one refusal message per cause; durable, idempotent transcript reconciliation; a task without a met goal ends as `workflow_complete`; event streams end at shutdown (task 7 timeout); SIGKILL harness with the production provider at four checkpoints. Full server Podman suite 942 pass / 1 known fail. See `PHASE20_PROGRESS.md` |
| 20C review | `b81eb88a` | Mock only. The 401 refresh-and-resend is now a counted model request of its own (budget, daily limits, ledger) and is not sent when refused; the daily limits are a database ceiling (migration 0046) held at the lowest value any panel declared and raised only by an explicit acknowledgement; migration 0045 checked on a copy of the pilot database (19 live requests for account 3, 18 on UTC 2026-12-12, default limits refuse further requests that day); crash-recovery gaps documented. Server race selection 38 pass, full server Podman suite 945 pass / 1 known fail |
| 20C crash tests | `381b0df7` | Mock only. Eight SIGKILL cases with the production provider: mid-stream (before and after the GET), between reservation and send (also at a stored daily limit), inside the operator resume (two points), inside the 401 resend (two points). Held after every kill, accounting never undercounts, approvals preserved, GET at most once; no defect found. `ARTEX_PLAN_DAILY_LIMITS_RAISE` is now `from=…,to=…`, bound to the stored limits it replaces, one-shot, exactly one of concurrent raises wins; limit history in the usage route. Full agent and server suites under the race detector: no race; server 947 pass / 1 known fail |
| 20C live | task 8 | Supervised live validation on binaries from `e1097650`. Pilot database migrated to 0046; stored limits blocked the run until the owner authorized a one-run raise (10/20 → 23/23, recorded, lowered back afterwards). 3 requests, SIGKILL while the GET waited for approval, restart, confirmed resume on the same approval request, owner approval, one GET, requests 4 and 5. Ended **held at the budget**, not `done`: the planner used request 5 to open a second intent because it read the fixture body `PILOT_SYNTHETIC_BODY` as a fabricated result. Nothing repeated; sixth request refused before sending. 24 live requests in total |
| 20C confirmation | task 9 | Straight run on the same binaries with a neutral fixture body: 5 of 5 requests, owner approval, one GET, `done` with `end_reason=workflow_complete`. One-run raise 10/20 → 28/28 authorized by the owner, recorded, lowered back. 29 live requests in total. The stopped container of task 8 was removed by the runner when the stack started (its inspect and logs are in the evidence) |
| 20D tier 1 | `d4407362` | Mock transport only. 20C closed within its synthetic pilot boundary (two residual findings recorded). A pilot task has a stored, immutable tool tier (migration 0047); tier 1 adds read-only tools over the task's own records (six graph reads for the planner, two traffic reads for the worker, confined to the task's own captured exchanges); no `record_fact`, no file tools, no new sandbox action. Unoffered tool calls hold the task. Full server Podman suite 955 pass / 1 known fail, also under the race detector. Design: `PHASE20D_DESIGN.md` |
| 20D tier 1 review | `6d0a4fa8` | Mock transport only. Self-review corrections: the pilot's traffic search is confined inside the store query (`SearchWithin`), so results and paging no longer depend on other tasks' traffic; the source-task guard holds across concurrent transactions (migration 0048, race reproduced first); a documentation count. Full regression with traffic, agent, db and server under the race detector: no race; server 955 pass / 1 known fail |
| 20D tier 1 safety | this commit | Mock transport only. Tier 1 is offline only in code (live ceiling constant 0; refused from the environment, at prepare, at start and resume); results a pilot task gives the model are screened for credential-shaped values and cut at 6,000 characters (GET result at every tier, all tier-1 reads); a panel without the capture ingest does not enter pilot mode; a request that ran uncaptured is reported as a capture fault to the task, the operator view and the log. Targeted guarded-path regression 86 pass, no race in product code |

## Fully implemented and validated (within the stated boundary)

These hold for a guarded task with the mock model and fixture tools, on
PostgreSQL with the runner and rootless Podman:

- Consent: per-run, per-task, owner- and session-bound, one hour, revocable,
  renewable by the owner; checked at every model request and every boundary.
- Immutable task identity (account, profile, model) and exclusive ownership
  of a task by one panel process.
- Human approval of each sandbox action; a restart never re-requests or loses
  an approval, and an automatic decision is never taken for a human one.
- Sandbox execution with a durable runner receipt per execution; an execution
  is never started twice.
- Default-deny egress per task scope; scope changes refuse a retry.
- Scoped capture of plaintext HTTP bound to the execution that produced it;
  a finding is verified only with complete lineage.
- Restart at six checkpoints of a tool call plus seven further scenarios;
  uncertain outcomes hold the task.
- Operator resume, retry as a new linked attempt, assessment, consent renewal;
  all authenticated, owner-only, audited, and enforced server-side.
- Action journal that the database refuses to change or delete.
- The same, run by the shipped binary with the embedded production frontend.

## Tested only with mock OpenAI responses

Everything about the agent loop. Specifically never run against the real
endpoint: tool-call request and response shapes, multi-turn history replay,
streaming behaviour and partial streams, usage accounting, rate limits and
quota errors, token refresh in the middle of a task, model refusals, and how
a real model behaves when a call is blocked, replayed or retried. The only
live inference in the whole project is Phase 2's single fixed prompt.

## ARTEX features unsupported or untested on the guarded path

- **Tools.** Since 18C a guarded task can be given ARTEX's own planner and
  worker tools through an admission table (`server/chatgpt_plan_tools.go`):
  graph, finding, traffic and file reads; `add_intent`, `prove_goal`,
  `report_finding`, `record_fact` and the other state writes; and `Bash`
  through the sandbox dispatch. Mock model only. Still not admitted:
  `shell_*`, file writes, browser, `WebFetch`/`WebSearch`, MCP servers,
  skills, custom tools, deferred tools via `ExecuteExtraTool`, scope-widening
  tools, background tasks, planner work control (`kill_work`, `steer_work`).
- **Agents.** Planner and worker only. Goal decomposition (`agent/goals.go`),
  chat/main agent, side questions, retest, reporting, and any sub-agent
  coordination are not journaled or continuable.
- **Evidence.** Plaintext HTTP only; HTTPS (`CONNECT`) is not decrypted and
  never counts as evidence. Since 18D a query string and a form or JSON body
  are kept when they pass a credential screen; a request with a cookie,
  bearer or custom header is still captured incomplete and is not proof.
  Kubernetes has no capture path.
- **Retry.** Only sandbox-dispatched actions; one attempt per action; the
  request must be identical.
- **Conversation.** After a retry or a provider failure the original worker
  conversation ends; the model continues through a new intent.
- **Operator UI.** One page with the owner's task list (18B); English only;
  approvals are decided on the separate approvals page, which is not part of
  the validation.
- **Deployment.** Root-started panel with privilege drop, release image, TLS,
  Kubernetes, pooled PostgreSQL connections.

## What prevents using a ChatGPT Plus subscription with the full agent system

In order of how hard a blocker each is:

1. **The production provider has never met the real endpoint.** (Phase 19
   wrote it; the text below describes the state before that.) Until the
   supervised pilot passes, the request shape is from documentation only.
   Original entry: **There is no production provider.** `CompatibilityProvider` accepts only
   `http://127.0.0.1:<port>/v1/responses`. A provider for the real endpoint
   must be written and validated against it, including the documented preview
   limits (input array, `store:false`, `stream:true`, namespaced function
   tools, no hosted tools, stop instead of switching billing path).
2. **The real tools are only partly admitted, and only against a mock.**
   18C admits the core planner and worker tools with a continuation class
   each. Everything interactive, third-party or panel-side is still refused,
   and no admitted tool has been driven by a live model.
3. **Authorization scope.** The database accepts only the
   `synthetic_local_fixture` scope, and guarded tasks are created only by the
   validation route. A real consent flow, bound to a real account and to a
   scope a human approved for real targets, does not exist.
4. **Budget and quota.** Since 18E every model request of a guarded task is
   counted before it is sent and a per-task limit stops the task. There is
   still no per-account or per-day limit and no reading of the
   subscription's own quota.
5. **Evidence over HTTPS.** Real targets are HTTPS; findings could not be
   verified through the lineage gate.
6. **Terms and policy.** Whether autonomous security testing is a permitted
   use of plan-based access under OpenAI's current terms, and target
   authorization for each engagement, are decisions for the account owner,
   not something code settles. Phase 4 and 5 quote the then-current public
   guidance; it must be re-read before any live use.

## Before a restricted local pilot

A pilot here means: the owner's own account, a live model, a synthetic target
on the owner's machine, fixture-level tools, every action approved by hand.

1. ~~Production-endpoint provider behind an explicit start-time switch~~
   (done, Phase 19, mock-validated). Still open: the single supervised live
   run, and a recorded-response conformance suite built from it.
2. A non-validation way to create one guarded task with real consent, still
   limited to non-public target addresses.
3. ~~Usage metering and a hard per-task stop~~ (done, 18E: request count).
4. Live failure handling: 401/refresh, 429, partial stream, mid-task revoke.
5. ~~Operator list of held tasks~~ (done, 18B).
6. A written pilot procedure and a go/no-go review of the phase reports.

## Next milestones, in priority order

1. ~~**18B — operator controls**~~: done (`46007358`).
2. ~~**18C — tool admission framework**~~: done; ARTEX's own planner and
   worker tools run on the guarded path in the shipped binary, mock model.
3. ~~**18D — capture completeness**~~: done for query strings and form/JSON
   bodies. Open: authenticated requests (headers) and HTTPS evidence, which
   need a design decision on storing credentials and on TLS interception.
4. ~~**Model request metering and per-task stop**~~: done (18E).
5. **Production provider** for the real endpoint behind an explicit
   start-time switch. Not started: it cannot be validated without a live
   request, which needs the account owner. This is now the first blocker.
6. **Pilot entry point**: a non-validation way to create one guarded task
   with real consent, limited to non-public targets.
7. **Live smoke run**, by the owner, after a review.

Milestones completed after this document was first written are recorded at
the end of `PHASE18_VALIDATION.md` and in later phase reports.

## Handoff (state after Phase 18F)

Everything that could be built and validated without a live model request or
a decision by the account owner is done. What is left is blocked on one of
those two.

Decisions only the owner can take:

1. **Live request.** Whether, and when, to send ARTEX agent requests with
   tools to the real endpoint from the owner's account. Until then a
   production provider cannot be validated, and writing one unvalidated
   would add risk without evidence. Includes re-reading OpenAI's current
   terms for plan-based access (see Phase 4 and 5 reports).
2. **Real consent scope.** The database accepts only the
   `synthetic_local_fixture` authorization scope (a committed migration). A
   pilot entry point needs a new scope value and a decision on what a human
   consents to (which targets, for how long, which tools).
3. **Credentials in evidence.** A request with a cookie, bearer or custom
   header is captured incomplete and is not proof. Making authenticated
   requests provable means storing those headers, or a keyed digest of them,
   in the panel. That is a data-handling decision.
4. **HTTPS evidence.** Real targets are HTTPS. Evidence needs TLS
   interception inside the task's egress proxy (a per-task CA trusted by the
   sandbox) or a different proof model. Not designed.

Engineering that does not need a decision but was not reached:

- Goal decomposition, side questions, chat, retest and reporting are not on
  the guarded path. For a guarded task they are either not used (validation
  tasks carry an explicit goal) or would run through the ordinary provider
  chain; this was not examined in depth and should be before a pilot.
- Approvals are decided on the approvals page, not on the recovery page.
- No per-account or per-day request limit; no paging in the task list.
- Kubernetes: no capture path, sandbox tests not run (no cluster).
- `sandbox/scoped_capture_podman_test.go` is not gofmt-clean since before
  Phase 18; left untouched.

Next implementation task once decision 1 is taken: a production provider
that reuses `buildCompatibilityRequestAdmit` and `consumeCompatibilityStream`
with the official endpoint, behind a start-time switch like validation mode,
first exercised by one supervised request with a read-only tool against a
synthetic target, with a budget of a handful of requests.

Test environment used throughout Phase 18 (all local, synthetic): disposable
PostgreSQL container `artex-p17-next-pg` on 127.0.0.1:55437, rootless Podman
5.4.2, images `artex-worker:local` and `artex-egress-proxy:phase18d`, Node
22.23.3. Reproduction commands are in `PHASE18_VALIDATION.md`.
