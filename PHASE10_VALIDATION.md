# Phase 10: guarded task lifecycle and container validation

Phase 10 used a loopback mock Responses service, synthetic accounts, disposable PostgreSQL databases, and a harmless graph observation. It made no OpenAI inference or production-target request. The ChatGPT Plan provider remains absent from the general task selector. **The requested full end-to-end guard chain did not pass; restricted task-selector exposure is no-go.**

## Actual component paths and changes

The extended `server/chatgpt_plan_engine_phase9_test.go` fixture still calls production `Engine.Run`, `Planner.Plan`, and `Worker.Execute`. The model uses the dedicated Responses adapter and the server's guarded OAuth token resolver. The planner dispatches an actual `add_intent`. The worker calls a narrowly allowed synthetic graph tool, then the fixture closes its goal. The task reaches `done` after multiple completed SSE turns. The fixture now installs a persisted `ask` rule in its disposable database, enables interception for the synthetic graph tool, observes a pending approval row, verifies zero writes while pending, approves through the production `Interceptor.Decide`, and verifies one write. A separate call through the same production guard is denied through `Decide` and is blocked; another pending call is cancelled and cannot be approved afterward. The existing target guard refuses an unapproved local `WebFetch` before network access.

Migration `0033_chatgpt_plan_task_binding.sql` adds an optional one-to-one task foreign key to local run authorization rows. `BindChatGPTPlanRunToTask` binds a fresh consent once; `ResolveChatGPTPlanTaskRun` rejects an unbound or different task. The engine fixture uses the task-bound resolver. Its token callback also checks the current model request's task scope and target-gate state, along with the existing authenticated session, owner, account, profile, model, entitlement, expiry and revocation checks. A task-context mismatch and revoked consent make no mock Responses request. Earlier standalone compatibility fixtures can still use unbound authorizations; there is no production task route to them.

The existing Docker sandbox end-to-end test now accepts `ARTEX_SANDBOX_TEST_SOCKET` so it can point at a disposable Podman socket without changing production defaults. No worker container settings were relaxed.

Changed files: `db/migrations/0033_chatgpt_plan_task_binding.sql` and `db/chatgpt_plan_runs.go` add task binding; `db/chatgpt_plan_runs_test.go` covers its authorization rules; `server/chatgpt_plan_guarded.go` checks task identity on every token resolution; `server/chatgpt_plan_engine_phase9_test.go` extends the real-engine fixture with approval, cancellation, ownership and revocation checks; `sandbox/docker_e2e_test.go` adds the socket override; this report records the results. No frontend or API-key provider source changed.

## Test evidence and guard results

| Boundary | Result | Limit |
| --- | --- | --- |
| Real engine, planner, worker and streamed function calls | PostgreSQL fixture passed: actual intent dispatch, worker tool call, graph node and task completion. | Worker graph write and goal closure remain synthetic tools; `record_fact` provenance and `prove_goal` were not exercised in this path. |
| Human approval | A pending persisted ask blocked the real worker; approved graph write ran once. A denied call through the real guard was blocked. Cancelling another pending call blocked it and made late approval fail. | Denial and cancellation were separate guard invocations, not full engine runs. Restart while pending and deduplication after recovery remain unproven. |
| Per-run authorization | Database and engine tests passed: one task binding, wrong actor/task rejected, task-context check, revoked consent blocked before model HTTP. | The fixture injects an authoritative provider resolver in process; no production task route exists. Legacy single-subject `ARTEX` login is not a multiuser identity model. |
| Scope | The actual task guard rejected an out-of-scope loopback `WebFetch`. | No approved target HTTP request ran inside this engine fixture. |
| Podman sandbox and socket-level egress | **Failed before worker start.** The real Podman Docker API returned HTTP 500, `unknown mount option "uid=10001"`, for the worker `tmpfs` ownership options. | No container execution or socket-level egress claim can be made from this attempt. Removing those ownership settings would weaken isolation and was not done. |
| Traffic, evidence, pacing | Existing isolated package regressions passed. | No target recorder capture, task-linked HTTP evidence, redaction assertion, or pacing sequence was produced by the engine fixture. The synthetic graph fact does not prove a goal through ARTEX evidence policy. |
| Cancellation, restart, quota, refresh and budget | Existing adapter and guard suites cover terminal SSE, incomplete calls, local 32,768 ceiling, refresh, quota and no fallback independently. | They have not been driven through a restarted or interrupted real engine task. Upstream tokens generated before cancellation remain unbounded by an API `max_output_tokens` control. |
| API-key providers | Broad Go regressions passed; no API-key code or routing changed. | The mock-only resolver offers no API-key fallback. |

## Failures and fixes

The first host PostgreSQL attempt hung because the Podman Compose database is unreachable at its private container IP from the host. Subsequent database tests ran in a disposable Go container on `artex_default`; the host's Go 1.27 toolchain was mounted because the cached Go image contains only Go 1.26.5. That test environment uses only a local PostgreSQL service.

The Podman Docker API rejected `uid=10001` on a worker `tmpfs` mount. A separate disposable `podman run --network none --read-only --tmpfs ... uid=10001,gid=10001 ... /bin/true` probe returned the same error, confirming this is a Podman mount-option incompatibility rather than a Docker API translation or test parser issue. The socket override made the failure observable; it did not alter worker mount or egress policy. A safe Podman-specific worker mount design must prove the same writable-user ownership and isolation guarantees before retrying the complete container test.

## Regression results

- All 35 Go source packages: passed with explicit package paths. `go test ./...` cannot traverse this checkout's permission-protected `data/exec-home`.
- PostgreSQL-backed `db` and `server` guarded authorization and real-engine fixture tests: passed in disposable databases.
- PostgreSQL-backed race run for `db`, `server`, `chatgptplan` and `agent`: passed. The focused `agent` race pattern matched no test names; its PostgreSQL-backed guard tests passed in the separate non-race run.
- Focused sandbox, intercept and traffic regressions: passed. The focused `egress` pattern matched no test names; its full package suite passed in the all-Go run.
- Frontend `test:auth`, `test:openai-compatible`, `test:scope-approval`, `test:task-egress-view`: passed in cached Node 22 container.
- Real Podman sandbox end-to-end test: **failed** at worker creation as described above.

## Official compatibility and decision

The [official plan preview limits](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) still require `store:false`, `stream:true`, replayed input-array history and no `max_output_tokens` field for this route. The [models and inference guide](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference) requires terminal `response.completed` and handling streamed usage-limit failures. The adapter retains the Phase 8 local ceiling and terminal tool-call buffering. Hosted tools and unsupported request controls remain unavailable; the test does not enable shell, scanners, external network or production targets.

**No-go for restricted task-selector exposure.** Complete one isolated engine fixture with real `record_fact`/`prove_goal`, approved HTTP traffic through the recorder, evidence linkage and redaction, actual Podman worker execution and socket-level egress denials, pacing, cancellation/restart recovery, approval replay protection, refresh/quota terminal behavior, and cumulative task budget settlement. Keep the provider test-only until those controls pass without weakening the worker's isolation settings.
