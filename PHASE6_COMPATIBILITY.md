# Phase 6: dedicated ChatGPT Plan Responses compatibility prototype

Validated 2026-12-08 on `feature/chatgpt-plan-provider`. This phase follows [the revised feasibility assessment](PHASE5_FEASIBILITY.md) and [Phase 4 controls](PHASE4_VALIDATION.md). The prototype uses loopback mock Responses servers and synthetic messages only. It is not registered in ARTEX's active provider registry, task selector, planner, worker, failover pool, or production OAuth inference route. No production target, scanner, shell command, or autonomous security-testing agent was invoked.

## Implemented interfaces and files

`chatgptplan/compat_provider.go` introduces `CompatibilityProvider`, which satisfies Norma v0.4.13's `llm.Provider` interface (`Stream` and `Complete`). `Complete` consumes the **same mandatory streaming HTTP request** and accumulates its events; it never sends `stream:false`. `CompatibilityConfig` requires a loopback mock `/v1/responses` URL, an in-memory grant with matching owner/actor IDs, explicit consent and plan scopes, and a server-side token-source callback. It accepts only harmless `fixture_*` function declarations under the documented `artex_fixture` namespace. It does not execute functions. Its HTTP client refuses redirects and does not use a proxy by default. Tokens are resolved per call; one pre-stream 401 triggers one forced refresh and one retry. Quota, in-stream authentication, refusal, incomplete, cancellation and all other failures stop without selecting another provider.

`chatgptplan/compat_provider_test.go` provides loopback mock-server and synthetic-history tests. `PHASE6_COMPATIBILITY.md` records this assessment. The previously revised `PHASE5_FEASIBILITY.md` is included in this branch's worktree/commit. Existing API-key provider code, profile tables, task engine, UI, sandbox, egress, approval and traffic-recording code are unchanged.

## Compatibility matrix

| Norma/ARTEX behavior | Prototype result | Remaining work before task integration |
| --- | --- | --- |
| `llm.Provider.Stream` | Implemented; emits text, one harmless function call and JSON argument deltas, terminal stop and usage. | Prove all event shapes, multiple/parallel calls, reasoning items, and model variants on current official route. |
| `llm.Provider.Complete` | Implemented by consuming SSE and returning Norma `Message`, stop reason and usage. | Confirm ARTEX nonstreaming session setting can safely use this method while the wire stays streaming. |
| Multi-turn history | Serializes system segments as `instructions`; user/assistant text and `function_call`/`function_call_output` items as ordered `input` array. | Full role/content validation, reasoning-item preservation where required, compaction, large-context limits and resumed task history. |
| Tool declaration | Sends one namespace containing allowed `fixture_*` function schemas; rejects Bash and other names. | Map real ARTEX tools to plan-supported namespace schemas and test their guards; no real tool is enabled in this phase. |
| Streaming completion | Requires `response.completed`; rejects incomplete, refusal, failed, empty completion and interrupted stream. Handles missing Content-Type only after SSE framing validation. | Confirm model-specific event variants and terminal error mapping with a consented, harmless live test before any deployment of this adapter. |
| Token accounting | Maps completed response input/output/cached tokens into Norma `Usage`; tested through Norma `Accumulator`. | Reconcile usage across safe retries and task budgets; unavailable usage must not imply a free request. |
| Cancellation | Context cancellation ends the HTTP request and stream with an error. | Wire task pause/stop/revocation to model-call cancellation and prevent post-cancel tool execution. |
| Identity, consent, refresh | Prototype constructor checks matching owner/actor IDs, consent and scopes; mock token source verifies account ID and forced refresh after 401. | Replace in-memory grant with authenticated, durable, per-run DB authorization; bind to validated OpenAI registration/workspace, user and task; reuse existing encrypted credential and serialized refresh path. Constructor fields alone are not authorization. |
| Quota/auth/no fallback | Mock HTTP and SSE errors stop; one pre-stream 401 can refresh; no alternate account, API key, task chain or global provider is reachable. | Preserve no-fallback under actual `taskLLMRuntime`, pause/resume, retries and failure escalation. |
| Sandbox/scope/egress/approvals | No tool execution or task registration; existing controls are untouched. | Prove that any future tool call crosses ARTEX's mandatory approval, sandbox, default-deny egress, scope and recording boundaries. Phase 4 synthetic target tests do not establish this for an OAuth task. |
| API-key providers | No changes to their constructors, config, routing or database tables. | Re-run broad regressions when a future task selector is changed. |

## Test results

The focused compatibility suite uses `httptest` only, with synthetic tokens, messages, model names, SSE events and a harmless `fixture_echo` declaration. It checks exact request controls and history order, namespace schema, tool-call event translation, Norma accumulation, cancellation, 401 refresh, quota and authentication stops, incomplete/empty/refusal/EOF failure, invalid grants, unsupported request options, redirect refusal without bearer replay, and fail-closed rejection of multiple tool calls. The existing OAuth/standalone tests remain separate and use mock services. No test contacts OpenAI or a target application.

Commands and results:

```sh
go test ./chatgptplan ./agent ./server ./egress ./traffic ./llmpool -count=1
go test -race ./chatgptplan -run TestCompatibility -count=1
go test ./sandbox -run 'Test(DockerBackendRecreatesProxyWhenScopeApproved|SandboxScopeDriftBlocked|TaskEgress|EgressPolicy|DockerBackendRejectsUnsafeExistingNetwork)' -count=1
go test ./db ./server -run TestChatGPTPlan -count=1
```

The first command passed in all six packages; `chatgptplan` was run again after the final namespace and URL-validation edits and passed. The compatibility race run and focused sandbox command passed. The DB/server command passed against disposable PostgreSQL database `artex_phase6_compat` on the local Podman network (three OAuth storage/lifecycle/terminal-refresh tests); that database was dropped afterward. Running the same DB tests without a PostgreSQL test configuration skips them, so the disposable database run is the substantive result. No live OpenAI request was made.

An attempted broader `go test ./sandbox -count=1` failed in two pre-existing Compose-render fixtures: `TestComposeSandboxConfigBoundary` and `TestComposeRunnerSocketIsConfigurable` could not unmarshal `docker compose config --format json` because this host's Podman-backed command emitted an ANSI escape before the JSON. `NO_COLOR=1 COMPOSE_ANSI=never` did not change that result. The focused sandbox policy tests above passed. This environment-specific failure did not arise from prototype code, which does not import `sandbox`.

## Official provider restrictions

OpenAI's [plan-use preview requirements](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) require `store:false`, `stream:true`, an `input` array containing needed history, and `instructions` or developer messages rather than explicit system items. HTTP must omit `previous_response_id`; `conversation`, `background`, `max_output_tokens`, `max_tool_calls`, `metadata`, `moderation`, `multi_agent`, `prompt`, `prompt_cache_retention`, `safety_identifier`, `temperature`, `top_logprobs`, `top_p`, `truncation` and `user` are unsupported. The prototype emits only `model`, `instructions` when present, `input`, a namespaced `tools` array when present, `store:false` and `stream:true`. It rejects Norma output cap, temperature, stop and thinking overrides instead of silently passing them through. Local budgets remain to be designed.

The preview supports namespaced function/custom tools or `additional_tools` input items, but not Responses `tool_search` or the listed hosted tools (image generation, file search, Code Interpreter, native computer use, hosted MCP/connectors). The [function-calling guide](https://developers.openai.com/api/docs/guides/function-calling) documents namespace shape and streaming function-call events. The [models-and-inference guide](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference) requires waiting for `response.completed` and handling in-stream usage-limit errors. The model/account/workspace may further restrict availability. This mock-only work does not prove that a particular live model accepts `artex_fixture` or any real ARTEX tool.

## Known limitations and decision

This is a **compatibility prototype, not a deployable provider**. It accepts only `127.0.0.1` mock endpoints and synthetic `fixture_*` tools. It currently rejects a second tool call in one response to avoid mis-associating Norma argument deltas; parallel/interleaved tool calls, output-item-only arguments, reasoning-item replay, model-specific token details, local tool budgets, persisted consent/revocation, authenticated account ownership, and task resume/recovery remain unimplemented. It does not execute any tool or exercise ARTEX's actual planner/worker with OAuth. Its token callback is a test seam; the production credential store is not passed into the task engine. Existing direct standalone inference remains the only deployed ChatGPT Plan use.

**Go for a further mock-only adapter/guard integration phase; no-go for task-selector exposure or real-target use.** The prototype demonstrates that the documented request shape can be translated to Norma's provider contract for one harmless function-call stream, with explicit fail-closed behavior. Further integration requires a durable per-run consent and owner binding, server-side token resolver, complete tool-event semantics, account/model pinning, budgets and quota stop, no-fallback task routing, and tests proving mandatory approval, sandbox, egress, scope and credential-safe recording. Review current OpenAI supported use and target authorization separately before any live security-testing workflow.
