# Phase 16: combined local task and conservative action recovery

## Decision

**No-go for restricted ChatGPT Plan task-selector integration.** An opt-in test now completes one mock-model task through the real engine, planner, worker, human approval, rootless Podman runner, Phase 15 scoped proxy and authenticated ingestion, PostgreSQL finding binding, and `prove_goal`. A new pre-dispatch journal prevents automatic replay of an uncertain guarded sandbox action. The requested six **actual panel process** restart checkpoints, an operator reconciliation workflow, and a durable runner execution identifier are still absent. The combined task is evidence that the components can work together; it is not an exactly-once guarantee.

Only a loopback mock Responses service, synthetic account, disposable PostgreSQL database, and isolated HTTP target were used. No live OpenAI request or production target was used. The general task selector remains unchanged.

## Production paths exercised

`TestPhase16ModelDrivenPodmanHTTP` uses `Server.New` and `Engine.Run`, a guarded task-bound `chatgptplan.CompatibilityProvider`, `Planner.Plan`, `Worker.Execute`, Norma streamed function-call dispatch, the production task interceptor and `Interceptor.Decide`, `agent.ExecInSandbox`, the authenticated `sandbox.Client`/`RunnerServer`, `DockerBackend` rootless Podman worker and per-task proxy, `EgressPolicy.DialPinned`, `traffic.ServeScopedIngest`, `traffic.Traffic`, `evidence.Store.Record`, PostgreSQL `finding_traffic_bindings`, and the real `prove_goal` implementation. The fixture's model-visible `fixture_http_get` tool is test-only: it invokes `ExecInSandbox` with a fixed harmless `curl` GET. The adapter correctly rejects unrestricted `Bash`; the fixture does not change that allowlist. Test-only `fixture_` wrappers delegate to ARTEX's actual `traffic_search`, `report_finding`, and `prove_goal` tools. `add_intent` is the real planner tool.

The path is: mock Responses on host → guarded planner intent → worker function call → persisted pending approval → approved decision → panel sandbox executor → authenticated runner → worker container → task HTTP proxy → scope/pinned dial → synthetic target → task proxy's private Unix ingestion socket → runner capability validation → central SQLite traffic index → PostgreSQL evidence snapshot and finding binding → goal proof. The global recording proxy is present because traffic capture is enabled, but the worker's HTTP request uses the per-task proxy and the central recorder has no additional outbound target path.

## One completed task trace

A passing opt-in run logged task `1`, intent `3`, goal `2`, finding node `4`, finding record `1`, approval decision row `1`, scoped exchange `scoped-a0632b5c3373276238f5cb08e83fd99c`, and evidence binding `1`. The mock Responses stream issued actual tool-call IDs `add_intent_1`, `fixture_http_get_3`, `fixture_traffic_search_4`, `fixture_report_finding_5`, and `fixture_prove_goal_7`; these IDs were consumed by Norma in that run. The IDs came from the fixture's model stream, PostgreSQL, and the traffic index; they are ephemeral disposable-fixture identifiers. The synthetic target's server-side operation counter was `0` while the tool was pending and `1` after approval and task completion. The task status became `done`, and the goal node state was `met` only after `prove_goal` checked the bound finding.

The index returned exactly one complete exchange owned by task `1`. Its saved request contained `/proof`, and its saved response contained `PHASE16_SYNTHETIC_PROOF`. The binding pointed to that exchange. The saved request-body SHA-256 was `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855` (empty GET body); response-body SHA-256 was `a09847824a946d083bfc0d02ef86657db159dbaa61ab23f809790dcc69119fd9`. The test read both through the actual traffic and finding stores and required a nonempty binding ID and digests. The proof concerns only the fixture-defined response marker, not a vulnerability in any real target.

## Action journal and restart behavior

Migration `0034_chatgpt_plan_action_recovery.sql` adds a task/intent keyed sandbox dispatch marker. The trusted engine installs a `BeforeExec` callback on its sandbox context. For a task with a bound guarded Plan run, `ExecInSandbox` requires the callback to commit the marker before it sends the runner request. The sandbox-scoped `WebFetch` wrapper also invokes it after scope validation and before its HTTP call. The database checks the trusted run task and exploration IDs and a running intent, serializes dispatches on the task row, and rejects a repeated dispatch of the same intent. A journal write failure prevents the runner call or `WebFetch` request. Other providers have no Plan binding and keep their prior execution path. A guarded planner `WebFetch` has no worker intent ID and is therefore held rather than dispatched; enabling that action safely needs a separate journal design.

Changed production files: `agent/sandbox.go` and `agent/webfetch.go` invoke the guard; `server/engine.go` installs it; `db/chatgpt_plan_action_recovery.go` and migration `0034` persist the marker; `db/exploration.go` blocks marked-intent replay; `server/server.go`, `server/task_control.go`, and `server/goals.go` hold recovery and admission. No Phase 15 proxy or traffic index implementation was replaced. Tests are in `agent/sandbox_dispatch_guard_test.go`, `db/chatgpt_plan_runs_test.go`, `server/phase16_podman_test.go`, and `server/phase16_recovery_test.go`; the scope fake was extended for the new query.

On recovery, an expired running intent with a marker becomes `paused`, never `open`. A fresh `Server.New` holds a nonterminal task with any prior Plan sandbox dispatch, even if an earlier intent completed, so the planner cannot silently create a replacement action after a restart. Task control and the common task-admission path refuse the hold. Claim, paused-claim, and rerun paths also reject a marked intent. This is intentionally conservative: a marker can have been written before a request reached the target, but ARTEX cannot infer that safely after interruption.

`TestPhase16RestartHoldsUnacknowledgedAction` closes one manager, constructs a new manager and server on the same PostgreSQL state, and verifies persisted consent ownership, the paused task and intent, denied resume and reclaim, and zero runner executions. `TestChatGPTPlanGuardedRunAuthorization` opens a fresh database handle after consent binding and tests wrong task/run attribution, repeated dispatch marking, second-intent refusal, expired-claim pause, and refusal to reclaim. `TestSandboxDispatchGuardRunsBeforeRunner` verifies that a journal error prevents the runner call. These are new-instance recovery tests in a Go process, **not** tests that terminate and restart the panel OS process at the six requested checkpoints.

| Requested checkpoint | Phase 16 result |
| --- | --- |
| Before approval | Existing guarded engine fixture and approval tests cover a pending decision; no panel process restart at this point. |
| While approval is pending | A pending approval is persisted and visible to another database connection in the Phase 10 fixture; no OS-process restart/replay test. |
| After approval, before execution | No restart test. The new journal is written immediately before a guarded sandbox dispatch, not at approval time. |
| After HTTP side effect, before execution acknowledgment | Fresh-server test verifies the conservative hold from a persisted marker, but does not interrupt a real target call at this boundary. |
| After ingestion, before evidence binding | No restart test. Phase 15 verifies idempotent ingestion separately. |
| After finding and binding | The combined task reached `done` with one operation; no process restart at this boundary. |

No operator reconciliation endpoint or explicit acknowledgment procedure was added. A held Plan task therefore remains blocked. Exactly-once execution is not claimed: the runner has no durable execution ID or target-side idempotency key, and a response can be lost after the target performs the action. The marker supplies an at-most-one automatic dispatch boundary only for a guarded task after recovery; resolving an uncertain effect still requires a design and operator workflow.

## Security checks and limits

The integrated fixture's Task B could not register Task A's scoped exchange; PostgreSQL left zero Task B findings. A direct worker inspection found no ingestion capability, OpenAI key, ChatGPT, OAuth, or synthetic access token in the worker environment. An out-of-scope `192.0.2.1` request failed at the task proxy and created no successful traffic entry; the isolated target's counter remained `1`. The approved request was captured through the authenticated Phase 15 channel. Phase 15's dedicated tests continue to cover forged/revoked capabilities, cross-task replay, partial captures, ingestion interruption, and idempotent redelivery. The existing guarded provider tests cover missing/revoked consent, incomplete streams, quota/authentication termination, and no provider fallback. These controls were not all reproduced inside the one combined task.

| Negative or recovery check | Executed result |
| --- | --- |
| Denied approval and canceled pending call | Phase 10 real guard fixture refused execution; late approval was rejected. |
| Task B evidence reference | Phase 16 combined fixture rejected binding and left zero Task B findings. |
| Forged or revoked ingestion capability; duplicate exchange | Phase 15 runner, traffic, and Podman tests rejected forged/revoked credentials and treated identical delivery idempotently. |
| Out-of-scope final dial | Phase 16 container request failed and produced no successful evidence; Phase 11 containment also blocked direct sockets. |
| Incomplete capture and recorder failure | Phase 15 evidence tests refused incomplete records; ingestion outage still allowed scoped egress but created no verified finding. |
| Journal write failure | Phase 16 agent test verified zero runner or `WebFetch` target calls. |
| Revoked consent, incomplete tool stream, quota/authentication error, provider fallback | Guarded Plan adapter and engine regressions passed separately; not all exercised in the combined Podman task. |

The fixture does not record an immutable link from a Norma tool-call ID to the approval row, runner execution, proxy lease identity, exchange, and binding. `sandbox.ExecResponse` has no execution ID, and the scoped owner row stores verified task ownership rather than a durable proxy instance ID. The approval and evidence IDs above are real, but the full provenance chain requested for Phase 16 is not yet a queryable record. The test does not prove HTTPS body capture: opaque CONNECT remains metadata only, and the Phase 13 upstream TLS verification behavior is unchanged.

## Validation and remaining gate

The opt-in combined Podman/PostgreSQL test passed with one target operation and the real finding/goal proof. The fresh-server recovery test and PostgreSQL action-journal tests passed.

| Check | Result |
| --- | --- |
| All Go source packages | Passed via explicit package paths. `go test ./...` cannot traverse this checkout's protected `data/exec-home` directory. |
| Disposable PostgreSQL focused suites | Passed for guarded consent/action recovery, engine fixture, scoped evidence, and claim fencing across `db`, `agent`, `server`, and `evidence`. |
| Full PostgreSQL server suite | Did not complete: `go test ./server -count=1 -timeout=12m` reached the 12-minute suite deadline while `TestRewriteRulesCRUD` was running. No assertion failure appeared before the timeout. `TestRewriteRulesCRUD` passed alone in 4.5 seconds; the focused Phase 16 PostgreSQL and end-to-end tests passed. |
| Rootless Podman containment and Phase 15 capture | Both passed. The worker retained UID/GID 10001, zero effective capabilities, read-only root, private tmpfs, resource limits, blocked direct/out-of-scope egress, and kill cleanup. The scoped capture test used the real runner and task proxy. |
| Race suites | Focused `agent`, `db`, `server`, `traffic`, and `evidence` tests passed. The first combined sandbox race attempt reused a PostgreSQL database whose encrypted test secrets had been written with a deleted temporary key; a fresh disposable database made the real Podman scoped capture race test pass. |
| Frontend | Node 22 cached-container auth, OpenAI-compatible, scope approval, task egress view, traffic stream, and reducer suites passed. Host Node 20 cannot load the TypeScript OpenAI-compatible test, so the final frontend run used Node 22. |
| Existing API-key providers | The all-package Go regressions passed; no API-key provider routing or selector source changed. |

The six requested OS-process restart checkpoints remain untested, including after the HTTP side effect before runner acknowledgment and after capture before evidence binding. The pre-dispatch marker deliberately stops those states for reconciliation, but no operator workflow can determine and acknowledge the target's actual outcome. The runner execution ID, durable proxy-instance provenance, and tool-call-to-approval-to-exchange chain also remain to be implemented and verified. Keep ChatGPT Plan unavailable in the general selector and retain the no-go decision until those requirements pass without changing scope, egress, approval, isolation, or TLS controls.
