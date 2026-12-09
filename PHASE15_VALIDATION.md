# Phase 15: authenticated scoped HTTP exchange delivery

## Decision

**Go for Phase 16 combined model-driven validation; no-go for ChatGPT Plan in the general selector or production target use.** Design B is implemented for bounded plaintext HTTP through the rootless Podman/Docker task proxy. A real worker request now produces a central, task-owned exchange without giving the central recorder a target-dial role. The full `Engine.Run` → model approval → worker → finding → `prove_goal` chain and durable action replay across a panel process restart remain unproven. No Elisa, other production target, or live OpenAI service was contacted.

## Implementation and trust boundaries

- `sandbox.DockerBackend` creates a random 256-bit capability for each task proxy instance, valid for 15 minutes. It mounts the panel's ingestion Unix socket directory into that proxy **only**. The worker's unchanged internal-network spec has no socket or capability. Scope change, proxy replacement, `Kill`, `Delete`, and runner recovery revoke the capability; a new proxy is made on the next exec when the lease is near expiry. The runner's authenticated `/v1/capture/validate` resolves a current capability to its task without accepting a task ID from the exchange request.
- The panel opens a Unix-only HTTP ingestion listener when the real traffic store and required sandbox client exist. It accepts events only while traffic capture is enabled and calls the authenticated runner to validate the capability. The exchange JSON contains no ownership field; unknown fields, including a forged `task_id`, are rejected. Arbitrary `X-Task-ID` headers have no effect. This listener has only a store operation and no target forwarding code. The global recording proxy's upstream setting and Phase 13 upstream TLS verification are unchanged.
- `sandbox.EgressProxy.handlePlainHTTP` captures after the existing `EgressPolicy.DialPinned` connection is established. It tees the HTTP request and response while forwarding normally, assigns a random stable exchange ID, and submits over the proxy-only socket. HTTP target dials still occur only in `DialPinned`; denied destinations create no successful exchange. CONNECT and SOCKS5 remain opaque tunnels with audit metadata only.
- Captures are limited to 64 KiB per body and a bounded event. Unknown or sensitive headers are omitted, query strings are removed from stored URLs, request bodies are not admitted to scoped evidence, and such requests are labelled incomplete. Truncated and interrupted response captures are labelled incomplete. The central store rejects unsafe headers, URL queries, request bodies, oversized payloads, and malformed completion claims. This protects the common credential-bearing request fields while explicitly limiting which HTTP actions can become complete evidence; URL path and response content may still contain target data and remain subject to normal evidence access control.
- SQLite stores the exchange, bodies, blob references, full-text row, and immutable `(exchange_id, verified_task_id, digest, complete, reason)` owner row in one transaction. Duplicate delivery of the same ID, task, and bytes returns the existing exchange; a changed payload or task is refused. The owner row is removed when its exchange is deleted. Body spills may leave an unreferenced blob after a failed transaction, which the existing cleanup can reclaim; they cannot create a finding.
- `evidence.Store.Record` and `Bind` compare every scoped reference with the finding's PostgreSQL task inside the evidence transaction and reject incomplete or cross-task captures. The task worker/planner/main-agent recorder in required-sandbox mode also rejects unowned legacy captures. Its proof checker is bound to the task and requires a complete scoped exchange. Manually authorized global traffic remains readable and bindable through the existing manual workflow, but cannot prove a sandboxed automated action. Existing content-addressed SHA-256 body verification, transaction rollback, and graph binding behavior remain in place.

## Actual local path and observations

`TestPodmanScopedCapture` built the Phase 15 proxy image, used ARTEX's authenticated runner/client, two concurrent rootless Podman workers and per-task proxy containers, a listener bound only to the isolated local `192.168.122.1` address, a private Unix ingestion listener, the real `traffic.Traffic` index, and a disposable PostgreSQL database. Each worker's ordinary `curl` used its container proxy settings. The target returned a distinct synthetic response for each task. The central index held two complete exchanges with different verified owners and matching saved request paths and response bytes. No explicit `--preproxy` or global recorder hop was used.

The test selected Task A's actual returned exchange ID and called the real `evidence.Store.Record` with Task A's synthetic PostgreSQL task and exploration IDs. The resulting finding had one binding to that exact ID. The same binding attempted for Task B failed before a Task B finding was committed. The worker's environment search found no ingestion capability, OpenAI key, ChatGPT, or OAuth variable. These are synthetic test findings, not claims about a vulnerability or a production target.

## Negative and recovery results

| Check | Result |
| --- | --- |
| Forged capability and unauthenticated runner validation | Rejected by the runner/ingress tests. Revocation makes the old capability invalid. |
| Forged task ID in JSON or HTTP header | Unknown JSON field rejected; header ignored, verified owner remains the runner's Task A. |
| Cross-task replay or binding | Different-owner replay rejected by SQLite ingestion; Task B's PostgreSQL binding of Task A's real Podman exchange rejected. |
| Byte-changed duplicate | Rejected; identical redelivery and redelivery after traffic-store restart are idempotent. |
| Denied destination | Rootless worker received HTTP 403 from task proxy; no successful exchange was stored for `192.0.2.1`. |
| Incomplete and unsafe capture | Incomplete owner state persists but evidence binding rejects it. Sensitive headers are omitted; query and request body disqualify a complete capture. Oversized bodies and unsafe fields are refused or incomplete. |
| Ingestion interruption | Closing the Unix listener also closes existing HTTP connections. An approved target request still completed during the outage but created no exchange. Reopening the listener restored capture on the next request. Egress policy stayed active throughout. |
| Persistent restart | A scoped exchange and its owner survived closing/reopening `traffic.Traffic`, and an identical replay remained idempotent. This is recorder storage recovery, not a full panel/engine process restart. |
| Evidence failure | The existing PostgreSQL evidence transaction rolls back failed task bindings; no cross-task or incomplete capture made a finding in the new tests. |

## Regression execution

- `go test ./capture ./sandbox ./traffic ./evidence ./server ./agent ./cmd/artex-runner ./cmd/artex-egress-proxy -count=1`: passed (the full `traffic` package took 113 seconds). Focused `chatgptplan` and server API-key/provider compatibility tests passed. No provider routing or selector source changed.
- Focused `-race` tests passed for `sandbox`, `traffic`, `evidence`, and `server`, covering scoped capture, runner leases, egress, TLS verification, and finding traffic. The real rootless Podman scoped test also passed under `-race` without PostgreSQL.
- Focused PostgreSQL suites for `evidence`, `db`, `agent`, and `server` passed in separate disposable databases; the new scoped evidence ownership test passed. The combined Podman/PostgreSQL test passed through a disposable loopback PostgreSQL port forward. All `phase15_%` databases and the forwarder were removed.
- Phase 15 egress-proxy and runner images built successfully. Node 22 frontend regression suites passed: auth 40, OpenAI-compatible 10, scope approval 11, task egress view 5, traffic stream 7, reducers 156.
- During development, the first denied-destination assertion used `curl` without `-f`, so curl returned exit 0 for HTTP 403; the test was corrected. Closing only the Unix listener left an existing keep-alive connection active; the listener wrapper now closes the HTTP server and active connections. The first combined PostgreSQL fixture omitted its disposable secret-key initialization; the fixture now initializes it. Final reruns passed.

## Remaining limits and Phase 16 gate

This phase supports complete evidence only for small plaintext HTTP requests with no request body, query string, or omitted header. The proxy does not decrypt HTTPS CONNECT and never labels CONNECT bytes as HTTP evidence. A capability expires after 15 minutes; the next runner exec rotates it, while a long-lived background service can continue egress without a complete capture after expiry. Ingestion loss does not block the approved target request, and the absence of a complete exchange blocks automated traffic proof. Kubernetes has no corresponding capture lease/mount implementation and therefore cannot produce task-owned worker exchanges through this path.

Phase 16 must run a mock Responses `Engine.Run` task through `Planner.Plan`, `Worker.Execute`, real human approval, the new Podman capture path, finding binding and `prove_goal`, including denial, revocation, cancellation, provider failure, and an actual panel process restart with action replay protection. Until then, keep ChatGPT Plan test-only and retain the production no-go decision.
