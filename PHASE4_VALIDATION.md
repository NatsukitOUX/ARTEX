# Phase 4: controlled local validation

Validated 2026-12-08 on `feature/chatgpt-plan-provider` after Phase 3 commit `0759c902`.

## Assessment

**Ready for explicit, local, harmless ChatGPT Plan model-profile tests. Not ready to use this OAuth provider for supervised bug bounty tasks or production security testing.** The OAuth profile is intentionally absent from `llm_profiles`, task and agent selectors, and the failover pool. This phase did not connect it to the task engine. No Elisa production service or other bounty target was contacted, and no unattended exploitation was enabled.

OpenAI's [open-source plan-usage overview](https://developers.openai.com/siwc/token-sharing-open-source) describes eligible local/open-source clients. The [current preview limits](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) require an HTTP `input` array, `store:false`, and `stream:true`, and exclude several request fields and hosted tools. ARTEX's fixed local test sends only `model`, one user input containing `Say exactly OK.`, `store:false`, and `stream:true`. The catalog uses the documented public `GET /v1/models`; inference uses `POST /v1/responses`. The OAuth profile has no arbitrary prompt, tool, background, or conversation-state route. OpenAI's [error guidance](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery) requires plan-use failures to stop rather than silently switch billing paths.

## Isolated synthetic fixture and results

The local application fixtures are Go `httptest` servers bound to local ephemeral ports. `TestAssessmentHTTPToolGatedRecordingProxyRedirect` uses one synthetic source app and one synthetic redirect destination. It asserts zero origin hits before approval; an approved source can be reached, while its redirect remains blocked until separately approved; then the recording proxy contains the expected three exchanges. No external target is part of this fixture. The ChatGPT tests use a mock OAuth/model/Responses server with synthetic tokens, catalog entries, SSE events and errors. They do not consume a live subscription during regression tests.

| Control | Evidence and result | Limit |
| --- | --- | --- |
| Default-deny egress | `sandbox.EgressPolicy` checks task domain/CIDR grants and resolved IPs; `TestDockerBackendRecreatesProxyWhenScopeApproved`, `TestTaskEgressNoScope`, and local gated HTTP tests passed. | This is task-worker egress, not the direct server-to-OpenAI OAuth route. |
| Mandatory human approval and scope boundary | The local redirect fixture required separate approvals for source and destination; scope-drift, operator-revocation and task-scope tests passed. An approval does not automatically widen worker egress. | These controls guard target requests only when a supervised task is admitted. They have not been exercised with an OAuth-backed task because that path is disabled. |
| Quiet pacing | `egress.Profiles["quiet"]` caps each host at 2 requests/s, burst 4, one in-flight request per host, and adds jitter; governor rate/burst/backoff tests passed. | Default is `off`; quiet mode must be selected before any future target work. The fixed OAuth test is one request and does not use target pacing. |
| Sandbox isolation | `ARTEX_SANDBOX` defaults to `required`; sandbox scope and policy tests passed. | A live container escape/isolation exercise was not performed in this phase. The OAuth profile is not available in a worker. |
| Traffic recording | The synthetic source/redirect fixture verified three recorded target HTTP exchanges. | OpenAI OAuth and Responses traffic uses the dedicated direct HTTPS client and is not put through the target recording proxy; bearer tokens must stay out of target traffic archives. |
| Credential protection | Dedicated OAuth tokens are encrypted at rest; status/profile routes return metadata only. Secret-box/key-rotation and OAuth mock tests passed. | Back up `keys/secret.key` securely; do not export tokens, authorization headers or raw sensitive response bodies. |
| Consent, quota and authentication | The local profile API rejects requests without `consent:true`; mock SSE quota returns 429, authentication failure stops after one refresh/retry, and terminal refresh clears unusable tokens. Tests passed. | Account eligibility and quota are determined by OpenAI at request time. |
| No unauthorized fallback | The OAuth model-profile table is separate from API-key `llm_profiles`; quota/auth errors terminate the local test and the mock call counts showed no alternate provider invocation. | No autonomous OAuth provider exists, so task-chain fallback behavior for it is intentionally unimplemented. |
| API-key compatibility | Existing profile count was unchanged through OAuth profile lifecycle; stored-key fallback regression passed. | Existing API-key profiles retain their own routes and settings. |

Focused regression command (against disposable PostgreSQL database `artex_phase4_validation` on the local Podman network):

```sh
go test ./chatgptplan ./db ./server ./sandbox ./egress ./traffic \
  -run 'Test(ChatGPTPlan|AssessmentHTTPToolGatedRecordingProxyRedirect|TaskEgress|TaskScope|SandboxScopeDriftBlocked|DockerBackendRecreatesProxyWhenScopeApproved|OperatorCompanyRevocationDropsEgress|AgentCompanyScopeNotPromoted|ProfilesRespectRateBurstConcurrency|Backoff|Wait|SecretBoxCrypto|RotateSecretKeyAtomically|LLMTestStoredKeyFallbackIsTrimmed)' -count=1
```

Result: the command exited successfully. Selected tests passed in `db`, `server`, `sandbox` and `egress`; `chatgptplan` and `traffic` had no names matching this focused expression. The `server` and `db` packages ran against PostgreSQL, including mock OAuth/Responses and the isolated HTTP apps. Phase 3's broader Go package run passed with one unrelated Podman Compose fixture skipped; its frontend regression suite passed.

## Safe configuration for local validation

1. Use a disposable ARTEX deployment and synthetic local target app; keep any real bounty domains out of the scope. `httptest` fixtures are the reproducible local app used above.
2. Keep `ARTEX_SANDBOX=required`. Set `ARTEX_NOISE_PROFILE=quiet` explicitly when testing target-request controls; `off` is the default. Keep the task's target gate enabled and approve each intended origin/CIDR through **Task Scope**. Verify that worker egress grants match the approval; an approval alone is insufficient.
3. Enable target traffic capture only for the synthetic app when evidence is needed. Inspect the captured destination and redact sensitive headers before sharing an export. Keep the OpenAI OAuth client outside that target capture path.
4. In **System → LLM**, use the connected ChatGPT Plan account and an authenticated catalog model. A local model-profile test requires the one-use consent checkbox and sends only `Say exactly OK.`. Stop on quota, refusal, authentication or incomplete-stream errors; reconnect when required. Never configure a substitute API-key profile as an automatic continuation of this test.
5. To repeat the isolated integration suite, run the focused Go command in a local Go container on the Compose network with `ARTEX_PG_*` pointing to a disposable database. Do not point tests at the production ARTEX database.

## Unresolved limitations and release gate

The successful live Phase 3 profile test proves OAuth, catalog, consent and one harmless streaming inference through the deployed UI. It does **not** prove that an autonomous or supervised security-testing workflow may use subscription resources. Before proposing any task-engine integration, separately design and test a per-run authorization boundary, explicit target scope, enforced quiet pacing, task budget and quota stop, no-fallback policy, sandbox/egress enforcement, approval persistence and revocation, and credential-safe traffic evidence. Re-review current OpenAI supported-use and account/workspace policy for that exact workflow. Until then, the provider remains local-test-only.
