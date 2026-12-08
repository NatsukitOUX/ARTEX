# Phase 8: local Norma budget compatibility and synthetic lifecycle validation

Branch `feature/chatgpt-plan-provider`, following Phase 7 commit `9bbbff3e`. This phase used loopback Responses servers, synthetic tool results and a disposable local PostgreSQL database. The ChatGPT Plan provider is still absent from ARTEX's general task selector and production planner/worker routing. No OpenAI inference or production security target was contacted.

## Root cause and compatibility fix

Pinned Norma v0.4.13 computes `maxTokens()` in `harness/query.go`: an explicit positive cap wins, otherwise it returns **32,768**. `streamAndExecute` puts that value in `llm.CompletionRequest.MaxTokens`, and `completeAndExecute` receives the same request. `agentcore.Options.MaxTokens` comes from ARTEX's worker/planner profile configuration. The previous ChatGPT Plan adapter rejected every positive `MaxTokens`; mapping it into `max_output_tokens` would violate the [official plan preview requirements](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations).

`chatgptplan/compat_provider.go` now interprets positive `MaxTokens` **locally**, in both `Stream` and `Complete`; a zero cap uses the same 32,768 default as Norma. It never serializes `max_output_tokens`. It aborts when observed output text plus function-argument UTF-8 bytes exceed the local ceiling, and requires terminal `response.completed` usage with `output_tokens` no greater than that ceiling. Missing or excessive terminal usage fails closed. Tool calls remain buffered until a successful terminal frame, so neither a cancelled stream, an incomplete function-call frame, nor a local budget failure can dispatch a tool. Other unsupported request controls, roles, history blocks, tool names and hosted output items are rejected. The API-key provider path and its output cap behavior are unchanged.

This is a **conservative local ceiling**, not an upstream generation cap. The byte limit can stop a response before the same number of model tokens would have been produced. Hidden model output can consume subscription resources before terminal usage is known; cancellation cannot retroactively prevent that charge. A failed `Complete` does not contribute returned usage to Norma because pinned Norma discards usage on completion errors. These limits prevent this prototype from promising an exact hard subscription budget. Existing ARTEX task token and turn meters, cancellation and forced wrap-up code are unchanged; they have not been wired to this OAuth provider's real task path.

## Changed files

| File | Change |
| --- | --- |
| `chatgptplan/compat_provider.go` | Local output budget for Stream/Complete; terminal usage check; complete-call requirement; unsupported hosted item rejection. |
| `chatgptplan/compat_provider_test.go` | Norma default-cap session, Stream/Complete budget, usage, incomplete-call and hosted-item regressions. |
| `chatgptplan/guarded_lifecycle_test.go` | Mock task-shaped Norma sessions, approval granted/denied, cancellation, PostgreSQL exploration graph updates. |
| `server/chatgpt_plan_guarded_test.go` | Supplies terminal mock usage now required by the local default cap. |
| `PHASE8_VALIDATION.md` | Evidence, boundaries and next-phase decision. |

## Mock lifecycle evidence

The database-backed fixture runs two Norma sessions against a loopback Responses server. A synthetic planner call to `fixture_add_intent` is first denied by a pre-tool approval hook, leaving the graph untouched. An approved call adds one intent. A synthetic worker call to `fixture_record_fact` adds a fact. Each call is returned through a namespaced function declaration, argument delta and completion, followed by a `function_call_output` on the next request. The server verifies that no `max_output_tokens` field is sent. Six model requests complete across the denied and accepted paths. Another test cancels after function arguments arrive but before `response.completed`; the mock tool executes zero times.

These are **task-shaped fixture sessions**, not instances of ARTEX's production `Planner`, `Worker` or `Engine`. The adapter still accepts only `fixture_*` declarations, while actual ARTEX agents publish broader graph, shell and network tool schemas. No actual planner-to-worker dispatch, restart, pause/resume, target traffic or evidence archive is activated. Existing guard regressions verify their own boundaries, but the complete approval → sandbox → scope → egress → pacing → traffic chain has **not** been proven end to end on this OAuth path.

| Requested boundary | Evidence and result |
| --- | --- |
| Stream and Complete | Mock SSE and Norma session tests pass with a local cap and unchanged official wire shape. |
| Multi-turn tools and history | Phase 7 sequential-call test plus this phase's function-result fixture pass. Interleaved calls remain rejected. |
| Cancellation and malformed streams | Pre-terminal cancellation executes no tool; incomplete call, missing usage, excessive usage and hosted item fail closed. Existing refusal/quota/auth/EOF tests pass. |
| Ownership, consent and refresh | Phase 7 PostgreSQL guarded-run tests pass again, including missing/revoked consent, wrong owner/session and account-bound refresh. The fixture itself uses synthetic grants. |
| Quota and fallback | Existing HTTP/SSE quota tests pass. This provider remains outside the API-key provider pool, so it has no alternate profile path. Task restart routing is not exercised. |
| Human approval | A synthetic hook denies or permits fixture graph mutations. Production approval gate integration remains unproven for OAuth tasks. |
| Sandbox, scope, egress, pacing, traffic/evidence | Existing relevant regressions pass; the new graph fixture has no target network or shell tool. No end-to-end OAuth task evidence archive exists yet. |
| API-key providers | Broad Go regressions pass; no API-key code or routing changed. |

## Tests

Passed:

- All 35 Go source packages via explicit package paths and `go test ... -count=1`. `go test ./...` cannot traverse this checkout's permission-protected `data/exec-home`, so explicit paths were used.
- `go test -race ./chatgptplan ./agent ./server -run 'TestCompatibility|TestChatGPTPlan|Test.*Approval|Test.*Egress|Test.*Scope' -count=1`.
- PostgreSQL-backed `go test ./chatgptplan ./db ./server -run 'TestCompatibilityGuarded|TestChatGPTPlan' -count=1` and `go test -race ./chatgptplan ./db ./server -run 'TestCompatibilityGuarded|TestChatGPTPlanGuarded' -count=1` in disposable Podman-network databases. The graph fixture passed with real PostgreSQL, rather than a skipped local test. The final PostgreSQL run also passed after the default-cap change. All Phase 8 test databases were dropped afterward.
- `go test ./sandbox -run 'TestComposeSandboxConfigBoundary|TestComposeRunnerSocketIsConfigurable|TestDockerBackendRecreatesProxyWhenScopeApproved|TestSandboxScopeDriftBlocked|TestTaskEgress|TestEgressPolicy' -count=1` on Podman.
- Frontend `test:auth`, `test:openai-compatible`, `test:scope-approval`, and `test:task-egress-view` under cached Node 22 Podman image.

No frontend source changed.

## Official support and remaining work

The [official preview](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) requires `store:false`, `stream:true`, an input array and replayed HTTP history, and excludes `max_output_tokens`, `previous_response_id`, `temperature` and other listed controls. It supports namespaced function/custom tools or `additional_tools` items but excludes listed hosted tools. The [inference guide](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference) requires a terminal `response.completed`; quota may fail after stream output has begun. This prototype implements a narrow namespaced function subset. It does not implement custom tools, parallel/interleaved calls, reasoning-item replay, hosted tools, audio/video, or account-specific model capability negotiation.

Before a later integration phase can enable actual ARTEX agents, it must map real agent tool schemas to the documented namespace without accidentally granting shell/network capabilities, keep mandatory approval at every side-effect boundary, bind task restart to durable consent and one OAuth account, enforce local cumulative budgets across agent turns and failures, and prove sandbox, scope, egress, pacing and traffic recording on a real isolated engine fixture. It must also decide how to account for `Complete` errors and upstream output that exceeds a local budget before cancellation reaches OpenAI. A real user/account authorization model is needed before multiuser use; current ARTEX login still has one legacy subject.

**Decision: go for a further isolated mock integration phase; no-go for general task selection or production security testing.** The Norma request-cap incompatibility is resolved for the mock provider contract, and local tool dispatch is fail-closed at terminal validation. The full ARTEX planner/worker guard chain and exact subscription budget guarantee remain unproven.
