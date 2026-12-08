# Phase 9: guarded real-engine mock integration

This phase extends the Phase 8 loopback prototype. It runs ARTEX's **production `Engine.Run`, `Planner.Plan` and `Worker.Execute` implementations** against a local mock Responses server and disposable PostgreSQL. There is still no ChatGPT Plan entry in the general task selector, no production task route and no live OpenAI or target request.

## Architecture changes

- `CompatibilityConfig.LocalGraphFixture` is an explicit loopback-only admission switch for a small test tool set: `add_intent`, `record_fact`, `WebFetch`, `TodoWrite`, plus the existing `fixture_*` names. `Bash`, scanners, shell and MCP names remain rejected. The default is off. The server's existing guarded provider constructor keeps it off; a separate unexported in-process fixture method enables it only for tests. The Responses URL must still be `127.0.0.1` with `/v1/responses`, and redirects are refused.
- ARTEX's `DynamicBoundary` is a local Norma prompt-cache hint. The adapter now validates it lies within the system-segment range and concatenates **all** system segments into `instructions`. It does not send an unsupported cache-boundary field or promise the same cache segmentation. Other unsupported request controls still fail closed.
- `agent/chatgpt_plan_phase9_test.go` invokes real Planner and Worker classes. A test-only `ToolResolve` hook restricts the session's declarations to the production `add_intent` handler and one synthetic worker graph-result function. The server engine fixture also adds a synthetic goal-closing function. Norma itself adds `WebFetch` and `TodoWrite`; the mock never requests them. Required sandbox mode removes background shell tools.
- `server/chatgpt_plan_engine_phase9_test.go` invokes real `Engine.Run` with an **authoritative** resolver pinned to the guarded OAuth provider. It persists per-run consent and uses the existing encrypted credential resolver on every model request. The test creates a task and goal, dispatches an intent through the real planner, claims and runs it through the real worker, writes one synthetic graph result, and closes the synthetic goal. A subsequent task reaches the same provider after consent revocation; no HTTP model request or intent is made. The fixture verifies the OAuth token is absent from the mock tool environment and that the sandbox runner's `Exec` path is never called.

Changed files: `chatgptplan/compat_provider.go`, `chatgptplan/compat_provider_test.go`, `server/chatgpt_plan_guarded.go`, `agent/chatgpt_plan_phase9_test.go`, `server/chatgpt_plan_engine_phase9_test.go`, and this document.

The engine test uses a stub runner **only for health admission**, with `ARTEX_SANDBOX=required`, because it deliberately enables no shell, scanner or target-network tool. This demonstrates that the engine requires a healthy runner before starting; it does **not** prove container isolation for an executed command. The worker's synthetic graph function and the synthetic goal-closing function write directly to the disposable graph and therefore do **not** prove ARTEX's `record_fact` provenance or `prove_goal` evidence policy. These fixture functions are not available in a production task.

## Results by boundary

| Boundary | Phase 9 result | Remaining gap |
| --- | --- | --- |
| Real task lifecycle | PostgreSQL fixture completes `Engine.Run` → real Planner → real `add_intent` → real worker claim/execute → mock Responses function/result → graph update → task `done`. | Synthetic worker fact and goal closure bypass production evidence proof handlers; no live provider route. |
| OAuth ownership and consent | The existing guarded resolver rechecks account, profile, model, actor, entitlement, session and consent before each token use. The engine fixture uses a persisted consent row; revocation blocks a later task before the mock server sees a request. | The authorization row is keyed by a run UUID, not yet linked to the task ID; full restart admission and multiuser identity are unproven. |
| Token refresh, quota and no fallback | Existing mock OAuth refresh and HTTP/SSE quota tests pass. The engine fixture's authoritative resolver has no API-key alternate path. | Expiry/refresh and quota have not yet been driven through the real engine loop. Repeated planner errors after revocation need a task-level terminal policy. |
| Human approval | Engine passes the task's real guard hooks to Planner/Worker; a separate task-guard preflight rejects an out-of-scope `WebFetch` request to local `127.0.0.1:9`. | No model-requested action waited for and received a human approval or denial inside this engine fixture. |
| Sandbox and egress | Required sandbox admission is exercised, no sandbox `Exec` occurs, `Bash` and scanner declarations are absent, and the task guard denies an unapproved local HTTP target before any request. | No real container command, proxy egress decision or network capture is exercised in the OAuth engine path. |
| Pacing, traffic and evidence | Existing ARTEX tests cover these controls independently; this fixture sends only model traffic to loopback and writes a synthetic graph node. | No target HTTP traffic, recorder proxy, verified evidence archive or request pacing sequence in this path. |
| Streaming, cancellation and budgets | Phase 8 and current adapter regressions cover terminal SSE, cancellation, incomplete calls, local 32,768 default ceiling and multi-turn tool results. The engine mock uses completed SSE with usage. | Task-level budget exhaustion, forced wrap-up, restart recovery, deduplication across process failure and accounting for output generated before cancellation are not proven end to end. |
| API-key providers | No API-key provider implementation or routing changed. | Broad regressions are run, but OAuth selector admission remains disabled. |

## Failures found and fixed

The first real Planner call failed before network because it supplied `DynamicBoundary=1` for two system segments. That field is local cache metadata; the adapter now validates its index and preserves both segments in `instructions`. A mock test verifies the exact concatenated value and absence of a wire field. The first server engine fixture failed credential verification because its synthetic credential issuer did not match the test OAuth client issuer; the fixture now sets that issuer. A completed synthetic goal did not wake the engine's goalless settlement branch; the fixture now sends a task notification when it closes the goal. These fixes did not change production API-key routing or target-guard behavior.

## Official limits and next gate

The [official plan preview](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) requires `store:false`, `stream:true`, an input array and replayed HTTP history, and excludes `max_output_tokens`, HTTP `previous_response_id`, `temperature` and the other listed fields. It supports namespaced function/custom tools or `additional_tools` items; hosted file search, Code Interpreter, native computer use, hosted MCP/connectors and `tool_search` are unsupported. The [inference guide](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference) requires terminal `response.completed` and handling quota failures that arrive in the stream. This prototype implements a narrow namespaced function subset and rejects interleaved calls and unsupported output items.

**Decision: go for another isolated integration phase; no-go for general task selection, autonomous security testing or production targets.** The real engine and agents can consume this adapter through an authoritative mock-only resolver. Approval grant/deny, real sandbox execution, default-deny egress, pacing, traffic capture, evidence provenance, quota/refresh under engine retry, task-bound consent across restart and task-level budget settlement still need one fully guarded synthetic fixture before admission.

## Test evidence

Passed:

- All 35 Go source packages with explicit package paths and `go test ... -count=1`. `go test ./...` cannot traverse this checkout's permission-protected `data/exec-home`, so package paths were enumerated from tracked Go source directories.
- `go test -race ./chatgptplan ./agent ./server -run 'TestCompatibility|TestChatGPTPlan|Test.*Approval|Test.*Egress|Test.*Scope' -count=1`.
- PostgreSQL-backed, race-enabled `go test -race ./agent ./server ./db ./chatgptplan -run 'TestChatGPTPlanReal|TestChatGPTPlanGuarded|TestCompatibilityGuarded' -count=1` inside a disposable Podman-network test container. The real engine and real planner/worker tests ran against PostgreSQL rather than skipping. All six Phase 9 databases were dropped afterward.
- Podman `go test ./sandbox ./egress -run 'TestComposeSandboxConfigBoundary|TestComposeRunnerSocketIsConfigurable|TestDockerBackendRecreatesProxyWhenScopeApproved|TestSandboxScopeDriftBlocked|TestTaskEgress|TestEgressPolicy|Test.*DefaultDeny' -count=1`; the sandbox cases passed. The broad Go run covered the full `egress` package suite; the focused pattern matched no egress tests.
- Frontend `test:auth`, `test:openai-compatible`, `test:scope-approval`, and `test:task-egress-view` in the cached Node 22 Podman image. No frontend code changed.

The engine test's initial failures were the cache-boundary incompatibility, synthetic issuer mismatch and missing goalless notification described above; each was fixed and rerun. No live OpenAI model, Elisa service or other production security target was contacted.
