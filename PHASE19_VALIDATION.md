# Phase 19: production ChatGPT Plan provider and the supervised live pilot

Branch `feature/chatgpt-plan-provider`. This phase adds the provider that sends
an ARTEX task's model requests to the documented ChatGPT plan endpoint, a
start-time switch that allows exactly one supervised task to use it, and the
offline validation of both. **No live model request was sent in this phase.**
Every test ran against a local mock; the general task selector is unchanged
and stays NO-GO.

Sources: OpenAI's Sign in with ChatGPT pages for open-source apps (overview,
models and inference, preview limitations, sign-in, accounts and sessions,
token reference, errors and recovery) and the Responses API reference for the
tool wire format, read on 2026-12-11.

## 1. What was built

### 19A. Production provider (`chatgptplan/production_provider.go`)

`ProductionProvider` implements Norma's `llm.Provider`. It shares its request
builder and stream parser with the loopback `CompatibilityProvider`: both now
go through one function (`streamResponses` in `chatgptplan/compat_provider.go`),
so the code the restart harness has exercised since Phase 17 is the code that
talks to the live route. What is specific to production:

| Requirement | How it is met |
| --- | --- |
| Only the documented endpoint | The URL is the constant `https://api.openai.com/v1/responses`. No configuration field, environment variable or request body can name another. Tests reach a mock by replacing the HTTP transport; the request is still addressed to the official URL and the test transport fails anything else. Redirects are not followed. |
| Granted OAuth permissions | The provider is built from the scopes stored with the account's last token response, and refuses unless both `chatgpt.tokens.use.direct` and `resource.invoke` are there. The same check runs when the pilot is prepared, when it is started, and before every model request (after any refresh). When the access token is a JWT, its `scope`, `aud` (`https://api.openai.com/v1`), `client_id` and `exp` claims are read before it is sent and a mismatch stops the request. The claims are not signature-verified: OpenAI verifies its own token; this only stops a request ARTEX can already see is wrong. |
| `store:false`, `stream:true`, complete history | Every request has exactly these top-level fields: `model`, `instructions`, `input`, `tools`, `include`, `store:false`, `stream:true`. The whole conversation is in `input`; `previous_response_id` is never sent. System text goes in `instructions`; a system-role message is refused locally. |
| Unsupported parameters | A request that needs `temperature`, stop sequences, a thinking option or any content the route does not take is refused before the network, not trimmed. `max_output_tokens`, `metadata`, `truncation` and the other fields the preview rejects are never produced. The output limit is enforced locally from the stream and the reported usage. |
| Namespaced function calls and results | Tools are declared in one namespace, `artex`, as `function` entries with `strict:false` (ARTEX's schemas are not written for strict mode). A call is accepted only if it names a declared tool in that namespace; it goes back in history as a `function_call` item with `call_id`, `name`, `namespace` and the arguments byte for byte, followed by its `function_call_output`. |
| Reasoning items | The request asks for `reasoning.encrypted_content`. A reasoning item that precedes a tool call is kept opaque, stored with the assistant message (and so with the continuation journal), and handed back in place before that call. OpenAI's function-calling guide requires this for reasoning models; with `store:false` it is the only way. |
| Incomplete responses | `response.incomplete`, a `completed` event whose status is not `completed`, an empty completion, unterminated tool arguments, a missing usage block, and a connection that ends inside the stream are all errors. Tool calls are released to the agent loop only after the terminal success event, so none of these lets a tool run. |
| Stream failures | `response.failed` and `error` events are classified by code. A transport failure is reported without the network stack's text. Cancelling the task ends the stream. |
| OAuth refresh | The token source refreshes two minutes before expiry under a per-account lock. A 401 that arrives before any stream data forces one refresh and one resend; a second 401 ends the request. A terminal refresh error clears the tokens (existing Phase 1 behaviour). |
| Usage limits | `subscription_sharing_usage_limit_exceeded` (HTTP 429 or mid-stream) is `quota_exhausted`; the hold text points to `https://chatgpt.com/settings/usage`. Nothing is retried and no reset time is assumed. |
| No API-key billing | The only credential the provider can obtain is the account's OAuth access token. A value shaped like an API key (`sk-…`) is refused before it is put in a request, at preparation, at start and per request. There is no second provider behind it and no retry on another route; a guarded task never receives the agents of the ordinary provider chain (unchanged from Phase 18). |
| Approvals, scope, provenance | Unchanged and still outside the provider: consent record, task ownership, request budget, continuation journal, human approval, sandbox dispatch, runner receipt, scoped capture. The provider is handed to a task only wrapped in the task's continuation journal. |
| Diagnostics | Each exchange is logged (`[plan-live] model request sent` / `response` with HTTP status and request id). An error keeps status, code, parameter path, body shape and request id, never the upstream message text. |

One behaviour was added to the continuation journal for live tasks
(`agent/continuation.go`, `HoldOnModelError`): a model request that was sent
and failed holds the task. Without it the agent loop would move on and ask the
model again for the next turn. It is set only for the live provider; mock
validation tasks behave as before.

### The switch: plan live pilot mode (`server/chatgpt_plan_pilot.go`)

Off by default. On only when the process is started with

```
ARTEX_PLAN_LIVE_PILOT=one-supervised-synthetic-task
ARTEX_SANDBOX=required
```

Any other value stops the start, as does combining it with
`ARTEX_PLAN_VALIDATION`. No request, setting, database row or UI control can
switch it on. It adds two routes and nothing else:

- `POST /api/chatgpt-plan/pilot/tasks` prepares the task and sends nothing.
- `POST /api/chatgpt-plan/pilot/tasks/{id}/start` starts it, and only with the
  confirmation phrase.

What the mode enforces:

- One pilot task per panel process.
- The caller must own the account behind the chosen model profile, and the
  account must be connected through `https://auth.openai.com` with both plan
  scopes.
- The target is one plain-`http` URL on a literal private, link-local,
  loopback or documentation address. The task's scope is that one address.
- Budget of three model requests (it can be lowered, not raised). The budget
  extension route answers 409 in this mode.
- Tools offered to the model: `add_intent` (planner), `fixture_http_get`
  (worker: one `curl` GET inside the sandbox, human-approved each time), and
  the agent loop's in-memory `TodoWrite` scratch list. Any other tool in a
  request makes the provider refuse the request.
- Resume and retry answer 409: a held pilot is not continued. Another pilot
  needs a new process.
- The consent scope recorded in the database is still
  `synthetic_local_fixture`; no migration was added.

### 19C. Supervised test: prepared, not run

Section 4 is the procedure. Nothing in it has been executed against OpenAI.

## 2. Offline validation (19B)

All of this ran against local mocks. In the server tests the production
provider is the real one; a test transport carries requests addressed to
`https://api.openai.com/v1/responses` to the mock and fails the test for any
other address.

### Provider (`chatgptplan/production_provider_test.go`, 14 tests)

- Endpoint is fixed; redirects are not followed (a 307 to another host is not
  followed and that host receives nothing).
- Grant: refused for another actor, no consent, missing either scope, a scope
  that is only a prefix match, no admission table.
- Multi-turn function call: exact top-level fields of the request, namespace
  declaration, `strict:false`, bearer token, no organization, project, cookie
  or API-key header; second request carries user message, reasoning item,
  namespaced call and its result in order, with no item ids and none of the
  fields the preview rejects.
- A call named `artex.http_get` without the separate field resolves to the
  declared tool.
- Two calls in one response; results serialized in order.
- Thirteen unsupported requests are refused with zero requests sent.
- Credential: API keys and JWTs for another client, another resource, without
  a plan scope or expired are not sent; a valid JWT and an opaque token are.
- Token source failure sends nothing.
- 401 → one forced refresh → success; 401 twice → authentication error after
  exactly two requests, upstream text not in the error.
- Thirteen plan errors (all documented `subscription_sharing_*` and
  `chatpass_v2_*` codes, `{"detail":…}` admission bodies, plain 429, 500, 400
  with a parameter path): one request each, classified, code, parameter,
  status and request id kept.
- Fifteen stream failures (usage limit mid-stream, error event, incomplete,
  connection cut at two points, unterminated arguments, empty completion,
  refusal, undeclared tool, foreign namespace, hosted-tool item, malformed
  event): one request each, no tool call released.
- Transport failure reported without network text; cancellation releases
  nothing.
- Reasoning items: kept only with encrypted content and under 512 KiB, sent
  back only from ARTEX's own envelope; the loopback provider neither asks for
  nor forwards them.

### Pilot mode with the real engine (`server/phase19_pilot_test.go`)

| Test | What it shows |
| --- | --- |
| `TestPlanLivePilotModeIsOffUnlessAcknowledged` | Off by default; seven wrong or unsafe configurations refused; sandbox must be required; validation mode does not switch it on. |
| `TestPlanLivePilotOffLeavesNoRoute` | Without the switch the routes do not exist and a live provider cannot be bound. |
| `TestPhase19PilotPreparationSendsNothingAndChecksTheAccount` | Seventeen refused preparations (no session, no consent, public/HTTPS/named target, budget above three, endpoint/model/API-key fields in the body, another owner's profile, account without either scope, account holding an API key) create no task. A good preparation sends nothing and contacts no OAuth endpoint. Second pilot refused. Nine wrong start confirmations refused. A second panel process does not start a task it did not prepare. `/api/llm` and `/api/llm/profiles` do not list the account or model. Revoked consent refuses the start. Zero model requests throughout. |
| `TestPhase19PilotUsageLimitHoldsTheTask` (Podman) | A 429 usage limit: one request, task held with code, kind and request id, no upstream text in the record, no further request; resume, retry, budget extension and second start all 409. |
| `TestPhase19PilotRefreshesOnceThenHoldsOnABrokenStream` (Podman) | 401 → refresh through the account's OAuth client → resend with the new token; stored credential replaced; counted once against the budget; the stream then breaks inside a tool call: task held, no intent created. |
| `TestPhase19PilotStopsWhenThePlanGrantIsGone` (Podman) | Start refused while the stored grant lacks the plan scope, zero requests; with the scope back, a 403 not-eligible response holds the task after one request. |
| `TestPhase19PilotEndToEndPodman` | The whole pilot with real engine, runner, rootless Podman and proxy: request 1 planner → `add_intent`; request 2 planner with the call, its reasoning item and its result in history; request 3 worker → `fixture_http_get`; the target is not reached before the human approval and is reached exactly once after it; the result is stored; the task is held at "model request budget (3 of 3)"; nothing continues it. |

### Shipped binary (`server/phase19_shipped_test.go`)

`TestPhase19PilotSwitchShipped` runs the built `cmd/artex` with the embedded
UI: three bad configurations exit at start; the default start has no pilot
route; with the switch the mode is announced in the log, the routes need a
session, a preparation without a connected account is refused, an `endpoint`
field is refused, a start without a prepared task is refused, the validation
routes are absent and the provider lists do not mention the Plan account. The
binary is given no ChatGPT credential and its outbound HTTPS is pointed at a
closed local port, so the test cannot reach OpenAI.

The shipped binary cannot be pointed at a mock in pilot mode, by design. The
model-driven shipped-binary evidence is therefore still the validation-mode
harness (Phases 17E–18F), which now runs through the shared wire code.

### Regression

Full sequence on the final code, each suite on a fresh database, 2026-12-11:

| Suite | Result |
| --- | --- |
| Frontend type check, lint, unit tests, production build | pass |
| `go vet`, builds of `artex`, `artex` with embedded UI, `artex-runner` | pass |
| `gofmt` | one file reported, `sandbox/scoped_capture_podman_test.go`, unformatted before this branch's work and not touched (the build step exits 1 for this alone) |
| `go test ./server` | pass |
| `go test ./db` | pass |
| `./agent ./intercept ./guard ./evidence ./traffic` with PostgreSQL | pass |
| All other packages without PostgreSQL | pass |
| Race: `intercept sandbox traffic evidence chatgptplan faultpoint`; `db`, `agent`, `server` plan subsets (server ×3) | pass |
| Sandbox with rootless Podman | pass, 2 Kubernetes tests skipped (no cluster) |
| Model-driven Podman tests: Phase 16, Phase 17D, and the five Phase 19 pilot tests | 7 pass |
| Restart harness, re-executed test binary | 4 tests, 19 scenarios pass |
| Restart harness and Phase 18/19 shipped tests, built `cmd/artex` | 7 tests, 23 scenarios pass, including `TestPhase19PilotSwitchShipped` |
| Panel process SIGKILL recovery | pass |

The first run of the sequence, before the reasoning round trip was added, had
one failure: `TestPhase19PilotSwitchShipped` assumed model profile id 1 did
not exist, and in the shared harness database it did, so the refusal was a 409
instead of a 403. The test now uses an id no test creates. The sequence was
run again in full after the last code change.

Reproduction of the Phase 19 tests (environment as in `PHASE18_VALIDATION.md`):

```
go test ./chatgptplan -run TestProduction -count=1
ARTEX_PG_DSN=… ARTEX_PHASE16_E2E=1 ARTEX_SANDBOX_TEST_SOCKET=/run/user/1000/podman/podman.sock \
  ARTEX_SANDBOX_TEST_TARGET_IP=192.168.122.1 ARTEX_PHASE18_PANEL_BINARY=<built artex with embedui> \
  go test ./server -run 'TestPhase19|TestPlanLivePilot' -count=1 -v
```

## 3. Limitations

- **Never run against OpenAI.** Everything about the live route is from the
  documentation. Section 5 lists what the first live request will test.
- **The budget of three does not close the loop on the worker's tool.** The
  planner uses two requests (its call and the turn after it) and the worker
  one. The worker's GET runs after approval and its result is stored, but the
  model is not asked a fourth time, so it does not see that result. The pilot
  does send one real tool result back to the model: `add_intent`'s, in
  request 2. Order between request 2 and 3 is not fixed.
- **A request refused locally still counts against the budget**, and the first
  live failure ends the pilot. Each further attempt is a new process start.
- **No resume, retry or restart recovery for a live task.** After a panel
  restart the pilot task has no provider and stays stopped. The durable
  continuation path is validated with the mock only.
- **503 is not retried.** The documentation allows bounded backoff; the pilot
  holds instead.
- **Reasoning items are kept only before tool calls.** One that precedes plain
  text is dropped.
- **`TodoWrite` is offered** alongside the two pilot tools. It is the loop's
  in-memory list and cannot be withheld without changing the agent package.
- **The start route reports success even if the engine then refuses to run**
  because the sandbox runner is down. Nothing is sent in that case, but the
  process's one pilot is used up. Check the runner first (procedure step 2).
- **ARTEX's ordinary planner and worker system prompts are what the model
  receives.** They describe security testing. See section 5.
- **Not re-verified this phase:** the OAuth revocation endpoint is hard-coded
  where the documentation says to discover it; the UI/UX guidelines page was
  not reviewed. Neither is on the pilot's path.
- **Unchanged from Phase 18:** HTTPS evidence, credentials in evidence, real
  target scopes, the rest of ARTEX's tools and agents, Kubernetes.

## 4. Supervised live test procedure

Run by the account owner, at the keyboard, on their own machine. Steps 1–6
send nothing to OpenAI. **Step 7 is the live step and needs the owner's
explicit go-ahead at that moment.**

1. **Account.** In an ordinary panel start (no pilot variable), open
   System → LLM, connect the ChatGPT account if it is not connected, and make
   sure a ChatGPT plan model profile exists. Note its id from
   `GET /api/chatgpt-plan/profiles`. Check
   `GET /api/chatgpt-plan/accounts`: the account's scopes must include
   `chatgpt.tokens.use.direct` and `resource.invoke`.
2. **Sandbox.** Runner and rootless Podman up, egress proxy image present,
   `ARTEX_RUNNER_URL` and `ARTEX_RUNNER_TOKEN` set as for the Phase 18
   harness. Confirm the runner's health endpoint reports `docker: true`.
3. **Synthetic target.** On a private address the sandbox can reach (the tests
   use the libvirt bridge, `192.168.122.1`), serve one fixed body:

   ```
   mkdir -p /tmp/pilot && echo PILOT_SYNTHETIC_BODY > /tmp/pilot/proof
   python3 -m http.server 18080 --bind 192.168.122.1 --directory /tmp/pilot
   ```
4. **Start the panel in pilot mode**, same data directory and database as
   step 1:

   ```
   ARTEX_PLAN_LIVE_PILOT=one-supervised-synthetic-task ARTEX_SANDBOX=required \
     ARTEX_RUNNER_URL=… ARTEX_RUNNER_TOKEN=… ./artex -addr 127.0.0.1:8080 -data <data dir>
   ```

   The log must contain `PLAN LIVE PILOT MODE IS ON`.
5. **Log in** and keep the session token:

   ```
   TOKEN=$(curl -s http://127.0.0.1:8080/api/auth/login -H 'Content-Type: application/json' \
     -d '{"username":"ARTEX","password":"<password>"}' | jq -r .token)
   ```
6. **Prepare the task** (sends nothing):

   ```
   curl -s http://127.0.0.1:8080/api/chatgpt-plan/pilot/tasks -H "Authorization: Bearer $TOKEN" \
     -H 'Content-Type: application/json' \
     -d '{"consent":true,"profile_id":<id>,"target_url":"http://192.168.122.1:18080/proof"}'
   ```

   Check the answer: `started:false`, `max_model_requests:3`, the model, the
   endpoint, and `start_confirmation`. The log says
   `No model request has been sent.` Under rootless Podman, make the task's
   two directories writable as the harness does:
   `mkdir -p <data>/tasks/<task_id> <data>/egress-audit/<task_id> && chmod 777` both.
7. **LIVE — only after the owner says go.** Start with the phrase from step 6:

   ```
   curl -s http://127.0.0.1:8080/api/chatgpt-plan/pilot/tasks/<task_id>/start \
     -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
     -d '{"confirm":"send live model requests for task <task_id>"}'
   ```
8. **Approve** the one `fixture_http_get` request on the approvals page (or
   deny it; a denial is also a valid run). Check the URL is the target from
   step 3 before approving.
9. **Observe.** `grep plan-live` in the panel log shows each exchange with its
   HTTP status and request id. The recovery page
   (System → Intercept → Reconciliation) shows the task, its hold reason and
   "3 of 3 used".
10. **Stop the panel** and start it again without the pilot variable.

Expected result of a clean run: three `[plan-live] … response status=200`
lines; one intent; one approval; one line in the target's access log; a stored
`fixture_http_get` result containing `PILOT_SYNTHETIC_BODY`; task held with
"model request budget (3 of 3)".

Reading a failure (all of them hold the task after the failing request):

| Hold reason contains | Meaning | Next step |
| --- | --- | --- |
| `unsupported`, HTTP 400, `param …` | The route rejected a request field; `param` names it (`include`, `tools[0].tools[0].strict`, `input[n]…`) | Code change, then a new pilot |
| `unlisted_function_call`, `code`/`param` set | The model's call came back in a shape the parser does not map to a declared tool; the two fields show the namespace and name received | Code change |
| `unsupported_output_item` | The model emitted an item type other than message, reasoning or function call | Code change |
| `quota_exhausted` | Plan usage limit | Wait; see ChatGPT Settings → Usage |
| `permission`, `subscription_sharing_user_not_eligible` or `chatpass_v2_*` | The account, workspace or client registration is not allowed plan usage | Not a code matter |
| `authentication` | Token rejected after one refresh | Reconnect the account |
| `refusal` | The model declined the prompt | See section 5 |
| `incomplete`, `interrupted_stream` or `transport_failure` | Network | New pilot |

## 5. First supervised live test: GO or NO-GO

**GO on the engineering side, conditional on two decisions that are the
account owner's.** NO-GO remains for the general task selector.

Why the engineering is ready:

- The switch is off by default, cannot be set at run time, and carries one
  task, three requests, one synthetic address and two tools.
- Nothing is sent before a confirmation that names the task.
- The provider cannot address another endpoint or use another credential, and
  every failure stops the task.
- The offline suite covers the request shape, multi-turn calls, results,
  reasoning items, interruptions, refresh, ownership, unsupported parameters
  and every documented error; the full regression passed (section 2).

What the live test is expected to answer, because the documentation does not:

1. Whether `include: ["reasoning.encrypted_content"]` and `strict:false` are
   accepted on the plan route. Neither is on the preview's list of unsupported
   fields; neither is confirmed by it.
2. Whether a namespaced call comes back with `name` and `namespace` as the
   API reference shows.
3. Whether history without item ids, with the reasoning item handed back, is
   accepted in request 2.
4. How the selected model behaves with ARTEX's planner prompt.

A failure on 1–3 costs one or two plan requests and yields the parameter path.

The owner's decisions:

1. **Use.** The requests carry ARTEX's planner and worker system prompts,
   which describe penetration testing, under the owner's ChatGPT account and
   an OAuth client registered as "ARTEX". The pages read say plan usage is for
   open-source and locally hosted apps and say nothing about permitted
   content. Whether this use is acceptable under OpenAI's terms for the
   account is not something this report can settle.
2. **The go-ahead itself**, given at step 7, after steps 1–6 have been checked.
