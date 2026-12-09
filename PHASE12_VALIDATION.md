# Phase 12: recording-chain investigation and admission result

## Decision

**No-go for the requested complete model-driven task and for ChatGPT Plan task-selector exposure.** This phase established that a rootless Podman worker can reach ARTEX's real HTTP recorder through a scoped proxy chain, and that a final `EgressPolicy` can deny an outside destination. It did **not** make that chain the production runner path, run `Engine.Run` through it, persist a finding from that execution, or prove restart-safe action replay. A recorder exchange alone is not a verified finding. No production service, Elisa target, or live OpenAI endpoint was contacted.

## Exact paths and the uncovered boundary

The production worker spec in `sandbox/docker.go` sets `HTTP_PROXY`/`HTTPS_PROXY` to `artex-egress-<task>:3128`, and `ALL_PROXY` to its SOCKS listener. `sandbox/proxy.go` checks the destination with `EgressPolicy.DialPinned` and writes the proxy audit. That proxy does not invoke `traffic.Traffic` or create an exchange in the recording index. The panel recorder is constructed separately by `server/manager.go` through `traffic.Open`; its `SetUpstreamProxy` is a **global** setting, not a task-specific policy binding. The worker's normal HTTP path therefore cannot supply a recorder exchange to `evidence.Store.Record`. Existing traffic exchange metadata does not carry trusted task, intent, or model request IDs.

`sandbox/recording_chain_e2e_test.go` is a disposable architecture probe that calls these real production components:

1. `RunnerServer.Handler` → authenticated `Client.Exec` → `DockerBackend.Exec` → rootless Podman worker.
2. The worker's explicit curl `--preproxy` selects its task SOCKS egress proxy and then a host-local `traffic.Traffic` HTTP recorder.
3. The recorder's configured upstream is a second `sandbox.EgressProxy` backed by `EgressPolicy`; that policy performs the final destination check before the synthetic target.
4. `traffic.Search` and `traffic.Get` read the stored request and response from the real recorder.

The second policy and curl's proxy arguments exist only in the probe. They are **not** wired into `DockerBackend` or `Engine.Run`. In particular, approving the recorder's address as a first-hop destination would not authorize arbitrary targets behind it; the final scoped policy is necessary. A production design must bind a task-specific recording path to the runner and enforce scope at its final dial, without accepting task identifiers from worker-supplied headers or making the recorder an unguarded egress route.

## Reproducible synthetic trace

With Podman 5.4.2, `ARTEX_SANDBOX_DOCKER_TEST=1`, `ARTEX_SANDBOX_TEST_SOCKET=/run/user/1000/podman/podman.sock`, and `ARTEX_SANDBOX_TEST_TARGET_IP=192.168.122.1`, the opt-in test passed. The worker reported UID/GID `10001:10001`, `/home/exec` ownership and mode `10001:10001 0700`, `NoNewPrivs=1`, zero effective capabilities, memory limit `2147483648`, PID limit `512`, and CPU quota `200000 100000`. The Phase 11 worker image, tmpfs settings, read-only root, and network arrangement were used unchanged.

The synthetic target received exactly one `GET /phase12-condition` and returned HTTP 200 with `PHASE12_SYNTHETIC_PROOF`. The recording proxy stored exchange `1796781735-0001`; `traffic.Get` returned the matching request path and response marker. The final proxy logged an allow decision for `192.168.122.1` and a deny decision for `192.0.2.1`; the latter address was refused before any target dial. No verified finding or task graph association was created from this exchange. The exchange ID is a test-run observation, not a stable fixture constant.

## Acceptance status

| Requirement | Result |
| --- | --- |
| Real model-driven `Engine.Run` → planner → worker → approved sandbox HTTP → recorder → finding/proof in **one task** | **Not demonstrated.** The earlier Phase 9–11 engine fixture still uses a synthetic graph-writing tool and stub runner; the new Podman probe has no model or engine. |
| Human approval, denial and cancellation | Production interceptor paths remain covered by the earlier PostgreSQL engine fixture; they were not combined with this HTTP action. |
| Consent, ownership, incomplete streams, quota/authentication failure and no fallback | Existing guarded adapter and PostgreSQL tests passed in this run; a restarted model-driven HTTP task was not exercised. |
| Socket egress and recorder capture | Passed in the isolated Podman probe, with a final scoped policy and one recorded local exchange. |
| Evidence provenance and failed-request finding prevention | Existing focused finding/evidence suites passed; the Podman exchange was not linked to a finding. No claim of verified vulnerability is made. |
| Actual process restart and replay-safe recovery | Not demonstrated in this phase. A fresh SQL connection is not a process restart. |
| Credential isolation | Phase 11 container checks remain applicable; this probe supplied only a disposable runner token and no OAuth credential to the worker. It does not prove a combined OAuth/recorder redaction boundary. |
| API-key providers | No provider routing or selector source changed; the all-package and frontend regressions passed. |

## Validation results and failures

- All 35 tracked Go source packages passed with `go test <explicit package paths> -count=1`. Explicit paths avoid the permission-protected `data/exec-home` directory.
- The opt-in `TestPodmanRecordingChainProbe` passed under real rootless Podman; its focused `-race` run passed. The probe initially queried recorder page 1, an offset of ten rows, and falsely reported no exchange. Correcting it to page 0 revealed the recorded HTTP 200 exchange. No recorder or sandbox option was removed.
- Disposable PostgreSQL focused suites for `db`, `agent`, `server`, and `chatgptplan` passed: guarded ChatGPT Plan, real-engine mock, finding traffic, and finding evidence patterns. The four temporary databases were dropped afterward. This was a focused run, not a full PostgreSQL or PostgreSQL race suite.
- Frontend auth passed on host Node 20. The host's OpenAI-compatible test could not load TypeScript under Node 20; the OpenAI-compatible, scope approval, task egress, traffic stream, and reducer suites all passed in the cached Node 22 image. No frontend source changed.
- A first PostgreSQL test-container attempt began resolving modules because its module cache was not mounted; it was stopped. A second attempt failed because the host Go toolchain's symlinked standard library was not mounted. The final offline run mounted both Go directories and the local module cache, set `GOPROXY=off`, and passed.

## Required next implementation gate

Build a task-bound recorder path whose **final** target dial uses the approved task scope and whose capture metadata is assigned by trusted runner/panel code. Then extend the mock Responses fixture to use the production `Bash`/HTTP action, real approval, traffic search, `report_finding` with an exact traffic reference, and `prove_goal` with the server-side proof checker. Persist an action identity before dispatch so process restart cannot rerun a completed call or auto-approve a pending one. Exercise the negative and provider-failure cases against that combined path before changing provider admission. The general task selector remains unchanged.
