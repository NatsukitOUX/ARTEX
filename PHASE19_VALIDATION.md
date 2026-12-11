# Phase 19: production ChatGPT Plan provider and the supervised live pilot

Branch `feature/chatgpt-plan-provider`. This phase adds the provider that sends
an ARTEX task's model requests to the documented ChatGPT plan endpoint, a
start-time switch that allows exactly one supervised task to use it, and the
offline validation of both. No live model request was sent while sections 1
to 5 were written; every test ran against a local mock. **One supervised live
request has been sent since, and it failed: see section 6.** The general task
selector is unchanged and stays NO-GO.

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
- **At most one HTTP GET per pilot task, to the approved URL only**, enforced
  at the sandbox dispatch and in the database (section 2a).
- Resume and retry answer 409: a held pilot is not continued. Another pilot
  needs a new process.
- The consent scope recorded in the database is still
  `synthetic_local_fixture`. The hardening pass added one migration,
  `0044_chatgpt_plan_pilot_tasks.sql`; 0037–0043 are unchanged.

### 19C. Supervised test

Section 4 is the procedure. It was run once on 2026-12-11; section 6 is the
record of that run and of the diagnostic change that followed.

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

## 2a. Hardening pass: one GET, to the approved target

Done after the first commit of this phase and before any live request.

### What could execute, before the pass

The pilot's worker had one tool that reaches the network,
`fixture_http_get`, and it was the validation-mode tool: it accepted **any**
plain-`http` URL on any synthetic address and ran
`curl -fsS --max-time 60 <url>` in the sandbox. Every such call goes through
one function, `Engine.dispatchGuardedSandbox`; there is no other route from a
guarded task to the runner. What limited the number of GETs was indirect:

| Existing control | What it limits | What it left open |
| --- | --- | --- |
| Prompt ("exactly one GET") | Nothing | Everything |
| Model budget of three | The worker gets one model response | One response can carry several calls |
| Action journal: one row per intent, and no second intent while another's action is unfinished | One execution per intent at a time | A second intent after the first is done; nothing ties the execution to the approved URL |
| Egress scope of one address | Which host is reachable | Any port and path on it; a URL the model chose |
| Human approval per call | Each call | An operator approving twice |
| Resume/retry refused in pilot mode | This process | A later process started in another mode |

So "one GET to the approved URL" was the expected outcome, not an enforced
one.

### What enforces it now

1. **A durable pilot record** (`chatgpt_plan_pilot_tasks`, migration 0044),
   written when the task is prepared: the approved URL, its address, who
   approved it, and one empty **GET claim**. A trigger makes the target
   immutable, lets the claim go from empty to taken once, never back, and
   keeps the row while the task exists.
2. **The tool** (`planPilotHTTPGet`) no longer takes the model's URL. The
   argument must equal the stored URL character for character, and the
   command is built from the stored URL:
   `curl -q -fsS --globoff --max-redirs 0 --retry 0 --max-time 60 -- <url>`.
   One execution is one request: no configuration file, no URL globbing, no
   redirect, no retry.
3. **The dispatch gate** (`admitPlanPilotDispatch`, called from
   `dispatchGuardedSandbox` for every pilot task in every panel mode, after
   the call is journaled and before the runner is asked for anything):
   - the request must be exactly that command, with no environment and an
     egress scope of the approved address alone (`checkPlanPilotRequest`,
     which also re-checks that the stored URL is a canonical plain-`http` URL
     on a synthetic address matching the stored address);
   - the dispatch must belong to its own journaled tool call;
   - it must take the GET claim: one conditional `UPDATE … WHERE
     get_claimed_at IS NULL`. Of any number of calls, approvals, workers or
     processes, one takes it. It is not given back if the execution is then
     interrupted, so the limit is "at most one", not "one that succeeded".
   The only dispatch admitted without taking the claim is the same journaled
   call re-entering after a restart when the claim is already its own; the
   runner's receipt then decides, as for any resumed action (reserved → start
   once; started → uncertain, held; completed → not run again).
4. **A database trigger on runner admissions**: for a pilot task, an
   admission row is refused unless its intent and request digest are the
   claim's. This covers first dispatch, resume and operator retry alike, from
   any process, including one that does not know about pilot mode.
5. **Start** re-reads the record: same owner, synthetic target, claim unused.

Consent, human approval, scope, the model budget and provenance (admission,
tool-call/approval lineage, capture session) are as before; the gate is an
additional refusal in front of them and removes none.

### Tests

| Test | What it shows |
| --- | --- |
| `db` `TestPlanPilotTaskAdmitsExactlyOneClaimedExecution` | HTTPS/empty/schemeless target refused; target, owner and row immutable; no admission before the claim; 20 concurrent claims from different calls and intents → 1 taken, 19 refused; claim cannot be released, re-aimed or re-timed by SQL; only the claimed intent and digest are admitted, once; a task that is not a pilot is unaffected. |
| `TestPlanPilotRequestMustBeTheApprovedGET` | 20 altered requests refused (other path, port, host, public host, HTTPS, second URL, `--next`, `-L`, globbing on, retries on, `-X POST`, `wget`, a shell, an environment, wider/second/other/domain/no/unparseable scope) and 5 inconsistent stored records refused. |
| `TestPhase19PilotDispatchAdmitsOneGET` | At `dispatchGuardedSandbox` with the journal's own one-intent control deliberately bypassed: wrong URL, wider scope, two URLs, missing or foreign tool-call id → refused, runner not contacted, claim untouched. Then 12 workers dispatch the approved GET concurrently → 1 reserve, 1 start, 1 admission, 11 refused. Afterwards the winning call again, another call, and both as resumed calls → no further reserve or start. |
| `TestPhase19PilotInterruptedGETIsNotRepeated` | The runner starts the execution and the connection drops: the same call, another call, and both on resume are refused or held as uncertain; still 1 start. A claim taken by a call that never reached the runner is finished by that call only, once. |
| `TestPhase19PilotManyApprovedCallsMakeOneGETPodman` | Real engine, runner, rootless Podman, proxy and target. The model's single worker response carries four calls: the approved URL twice, another path on the approved host, another host. The operator approves all four. The target's log: exactly one `GET /proof`. One admission. Second start 409, no resume offered. A budget of four is refused at preparation. |

The earlier pilot tests (section 2) pass unchanged on the new tool.

### Runs after the pass (2026-12-11, each suite on a fresh database)

| Suite | Result |
| --- | --- |
| `go vet` on `server db agent chatgptplan sandbox cmd/...` | pass |
| `gofmt` | only `sandbox/scoped_capture_podman_test.go`, as before, untouched |
| `go test ./db` (full, includes migration 0044 and the claim test) | pass |
| `go test ./server` (full) | pass |
| Race: `./db -run Plan`; `./server -run 'TestPhase19\|TestPlanPilot\|TestPlanLivePilot\|TestPlanDispatch'` | pass |
| Podman, model-driven: Phase 16, Phase 17D, the five earlier pilot tests, the three new server tests | 10 pass |
| Shipped binary (rebuilt): restart harness, Phase 18 shipped tests, `TestPhase19PilotSwitchShipped` | 7 tests, 23 scenarios pass |

Not rerun in this pass, because nothing they cover changed: the frontend
suites, the sandbox package's own Podman suite, the re-executed-test-binary
harness and the panel SIGKILL test. No request went to OpenAI.

### Final preflight: curl configuration files

`curl` reads `$CURL_HOME/.curlrc`, `$XDG_CONFIG_HOME/curlrc` or
`$HOME/.curlrc` before its command line unless `-q` is the **first**
argument. The worker's home, `/home/exec`, is a writable tmpfs and the first
version of the pilot command had no `-q`.

Measured in a real worker under rootless Podman, with a planted
`/home/exec/.curlrc` (`url = …/planted`, `request = "POST"`,
`data = "planted=1"`, `header = "X-Planted: yes"`, `location`):

| Command, same worker, file in place | The target saw |
| --- | --- |
| Pilot command without `-q` (before the fix) | `POST /planted` and `POST /argv`, both with the planted header and body |
| Pilot command with `-q` first | one `GET /argv`, no planted header, no body |

The same run also showed that the pilot's guarded execution was given a new
worker by the runner, whose home was empty: the file planted before the start
was not there when the pilot's GET ran. So the exposure needed a file to
appear in the home of the worker that runs the one guarded command, and the
pilot offers the model no tool that writes one. `-q` removes the dependence
on that.

- `planPilotArgv` now starts `curl -q`. The dispatch gate compares the whole
  argument list, so a request without `-q`, with `-q` elsewhere, or with
  `-K <file>` is refused (three cases added to
  `TestPlanPilotRequestMustBeTheApprovedGET`, 23 altered requests in all).
- `TestPhase19PilotIgnoresPlantedCurlrcPodman`: plants the file through the
  runner; shows a plain `curl` in that worker obeys it (control); runs the
  pilot's exact command in that worker and requires one unaltered GET; then
  runs the whole pilot and requires exactly one unaltered `GET /proof`.
  It failed before the fix with the first row of the table above.

Runs after this change (2026-12-11, fresh databases): all thirteen pilot tests
with rootless Podman pass; the same set under the race detector passes;
shipped binary rebuilt, `TestPhase19PilotSwitchShipped`,
`TestPhase18CArtexToolsShipped` and `TestPhase18EModelBudgetShipped` pass;
the full `go test ./server` passes. No request went to OpenAI.

Proxy variables are still read from the environment; the sandbox sets them
itself and the gate refuses a request that carries any environment.

### Left as it is

- **The operator is still asked to approve calls that will be refused**
  (a repeated call, or one for another URL). Approval comes before the tool
  body, as for every guarded tool, and was not reordered. Approving such a
  call does nothing; the model is told "refused, nothing was requested".
- **"One GET" is one `curl` execution.** `curl` is told not to glob, redirect
  or retry; the runner starts an admitted execution once. A TCP-level
  retransmission is not an HTTP request and is not counted.
- **The egress scope is an address, not a URL.** The proxy would let the
  sandbox reach another port on the approved address; the fixed command is
  what prevents it.
- **Validation mode's `fixture_http_get` is unchanged** (any synthetic URL,
  mock model only).

## 3. Limitations

- **One live request, which failed before the stream was read** (section 6).
  Everything else about the live route is still from the documentation.
  Section 5 lists what a live request is expected to test; none of it has
  been answered yet.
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

   The log must contain `PLAN LIVE PILOT MODE IS ON`. This start applies
   migration 0044 (one new table and two triggers) to that database.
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
   endpoint, `target_url` (it must be the URL from step 3, exactly) and
   `start_confirmation`. The log says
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
   step 3 before approving. If a second approval request appears, the model
   asked again: deny it. Approving it would not cause a second GET (section
   2a), but there is no reason to.
9. **Observe.** `grep plan-live` in the panel log shows each exchange with its
   HTTP status and request id. The recovery page
   (System → Intercept → Reconciliation) shows the task, its hold reason and
   "3 of 3 used". The GET claim is in the database:
   `SELECT target_url, get_claimed_at, get_tool_use_id FROM chatgpt_plan_pilot_tasks WHERE task_id=<task_id>;`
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
- The task's one GET, to the approved URL, is enforced at the sandbox
  dispatch and in the database, not by the prompt (section 2a).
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

## 6. First supervised live request (19C) and response diagnostics

### The run, 2026-12-11

Carried out by the account owner's instruction, following section 4, with the
binary built from `5851f5f3`.

What differed from the procedure as written:

- **The owner's installation was at migration 31, not 43.** Its database (the
  Compose stack's volume) holds the only real ChatGPT connection. Starting
  this branch's binary on it would have applied 0032 to 0044, after which the
  installed image no longer starts. The pilot therefore ran on a restored
  `pg_dump` of that database in the local test PostgreSQL; the original was
  dumped and left as it was.
- **The existing connection could not be used as it stood.** It predates
  migration 0032, so it had no owner, and the pilot refuses an account the
  caller does not own. The owner reconnected through OAuth in an ordinary
  panel start; nothing was written to the credential row by hand.
- **Task directories were not made world-writable.** Mode 0770 with an ACL
  entry for the container user's mapped uid was enough for the worker and the
  proxy under rootless Podman; `chmod 777` in step 6 is not needed.
- The panel listened on the OAuth callback port (8787), since the callback is
  served by the panel itself.

Before the start: one task, `started:false`, budget 3, model `gpt-5.6-luna`
(listed for the account), target `http://192.168.122.1:18080/proof` on the
host's inactive libvirt bridge, GET claim empty, target log empty, runner
`ok`/`docker:true`. A sandbox probe reached the target through the task proxy
and got 403 for another private address, the LAN address and a public name. A
second preparation was refused with 409. The resume, retry, budget and start
routes were not called for testing on the live task.

The owner authorized task 1 by name. Result:

| | |
| --- | --- |
| Model requests sent | 1 of 3 (planner), to `https://api.openai.com/v1/responses` |
| Response | HTTP 200 after about two seconds, no `X-Request-Id` |
| Outcome | Refused by the provider before the stream parser: `upstream_error, HTTP 200, shape unexpected_content_type` |
| Task | Held, "the model was not asked again"; requests 2 and 3 not sent; nothing retried |
| Tools | None called; no intent, no approval request, no sandbox dispatch |
| Target | Not contacted; access log empty; GET claim unused; no runner admission |
| Tokens counted | 0 in, 0 out |
| OAuth | No refresh |

The panel was then stopped. Task 1 stays held in the pilot database; it is not
resumed or retried.

### What the record did not say

The provider reads a 200 response as a stream when its `Content-Type` is
`text/event-stream`, or when the header is absent and the body begins with one
framed Responses event. It had already classified the response when it
refused it, but only the shape reached the hold reason and the log. So the run
does not show whether the header was absent, or which type it named, or what
kind of body came with it. The four questions of section 5 were not reached.

### A defect found while reading the code

For a response without `Content-Type`, the first event was read with a 4096
byte line buffer, and a longer first line was treated as "not a stream". The
first event of a real response, `response.created`, repeats the request's
instructions and tool declarations. For an ARTEX planner request that is many
times 4096 bytes; for the Phase 2 standalone prompt, where the live route was
seen to answer without `Content-Type`, it was not. A valid headerless stream
for a task request was therefore refused offline, in a test, with exactly the
shape the live run recorded.

**This is a possible cause of the live failure, not an established one.** The
live response was not kept, and a JSON or HTML body would have produced the
same record.

### Changes

- `chatgptplan/responses.go`
  - `openResponseStream` is now the single decision for both the standalone
    request and the task providers. Acceptance is unchanged in kind:
    `text/event-stream`, or no header and a typed first Responses event.
    JSON, HTML and every other type are still refused, including when their
    body is a valid stream.
  - A refused response is classified with fixed labels only (below). A body
    that came with a wrong header is classified from its first 512 bytes; it
    was previously not read at all (`unread`).
  - The first event of a headerless body may now be as long as the stream
    parser's own line limit (2 MiB per line, at most two lines), instead of
    4096 bytes. Beyond that the response is refused as `line_too_long`.
  - `text/plain` is named as a media type instead of falling under `other`.
- `chatgptplan/compat_provider.go`: uses `openResponseStream`; the wire has a
  `reject` callback next to `observe`.
- `chatgptplan/production_provider.go`: logs
  `[plan-live] model response rejected: unexpected_content_type` with the
  labels.
- `server/chatgpt_plan_pilot.go`: the hold reason includes the labels.
- `server/chatgpt_plan.go`: the standalone test route's error answer includes
  the two new fields.

Diagnostic fields of a refused 200 response (`chatgptplan.APIError`):

| Field | Values |
| --- | --- |
| `upstream_status` | 200 |
| `request_id` | The `X-Request-Id`, kept only if it is at most 128 printable ASCII characters (unchanged) |
| `content_type_header` (new) | `present`, `absent` |
| `media_type` | `missing`, `invalid`, `text/event-stream`, `application/json`, `application/problem+json`, `text/html`, `text/plain`, `other` |
| `body_format` | `sse`, `json`, `html`, `empty`, `other` |
| `stream_start` (new; headerless bodies only) | `empty_body`, `line_not_terminated`, `line_too_long`, `event_not_a_response_event`, `no_data_line`, `data_not_json`, `data_not_a_response_event` |

A hold now reads, for example: `the plan request failed: upstream_error, HTTP
200, shape unexpected_content_type, content-type header present, media type
application/json, body format json, request req_…; the model was not asked
again`.

Not recorded, by construction: header values (MIME parameters included), any
byte of the body, the access token, cookies. The labels are constants chosen
by comparison; nothing from the response is copied into them.

### Tests

New, all offline (a test transport carries requests addressed to the
official endpoint to a local mock):

| Test | What it shows |
| --- | --- |
| `chatgptplan` `TestProductionRejectedResponseDiagnostics` (21 cases) | HTTP 200 with `application/json` (plain, with charset, problem+json), `text/html`, `text/plain`, an unlisted type, an empty octet stream, a malformed header carrying a marker, a header that is one word; a JSON or plain-text header on a body that is a valid stream; 3 MiB bodies with a marker at the start or the end; no header with JSON, HTML, text, nothing, a foreign event, a foreign event name, non-JSON data, and a first line that never ends. Each: refused, one request, no event released, the expected four labels, the request id kept, one bounded log line with the labels, and no body text, header value, cookie or access token in the error, its JSON form or the log. |
| `chatgptplan` `TestProductionAcceptsOnlyEventStreams` (8 cases) | `text/event-stream` (plain, with charset, upper case) and a headerless valid stream are read: one tool call, one completion, nothing logged as rejected. Includes a first event of about 600 KB with and without an `event:` line; the headerless one was refused before this change. |
| `chatgptplan` `TestFirstSSEEventSniffIsBoundedAndReplayed` | The sniff hands back every byte it read; an endless first line stops at the limit. |
| `chatgptplan` `TestStandaloneResponsesRejectsOtherContentTypesAndBodies` (existing, updated) | The standalone route now classifies the body of a wrongly typed response instead of reporting `unread`. |
| `server` `TestPlanModelErrorReasonNamesTheResponseClassification` | The hold text carries the labels; an unrelated error reads as before. |
| `server` `TestPhase19PilotUnexpectedContentTypeHoldsWithLabels` (Podman, real engine) | The live failure reproduced with a JSON answer and with a headerless HTML answer: one request, task held with the labels in its record, no body text or token there, usage 1 of 3, no tool call, no admission, GET claim unused, second start 409, no further request. |

Runs on the final code, 2026-12-11, each database suite on a fresh database:

| Suite | Result |
| --- | --- |
| `go vet ./chatgptplan ./server ./agent ./db`; `gofmt` on the changed files | pass |
| `go test ./chatgptplan` | pass |
| `go test -race ./chatgptplan` | pass |
| `./server -run 'TestPhase19\|TestPlanLivePilot\|TestPlanPilot\|TestPlanModelErrorReason\|TestPlanDispatch'` with rootless Podman and the rebuilt shipped binary | 16 pass: the 13 earlier pilot tests unchanged (budget, approval, one GET, curl `-q`, refresh, usage limit, shipped switch), `TestPlanDispatchWithoutAJournaledCallFailsClosed`, and the two new ones |
| The same selection under `-race` | pass |
| `TestPhase16ModelDrivenPodmanHTTP`, `TestPhase16RestartHoldsUnacknowledgedAction`, `TestPhase17DModelDrivenLineagePodman` (mock model through the shared wire code) | pass |
| `go test ./agent` with PostgreSQL | pass |
| `go test ./server` (full), with only `ARTEX_PG_DSN` set, as in the earlier regressions | pass |

Not run in this pass: the frontend suites, `./db`, the sandbox package's own
Podman suite, the restart harness and `TestPhase18CArtexToolsShipped` /
`TestPhase18EModelBudgetShipped` (selected, but skipped by their own
environment gate). Nothing they cover was changed, except that the restart
harness's mock goes through `openResponseStream` with `text/event-stream`,
the path the Phase 16, 17D and 19 Podman tests above exercise.

One run to disregard: the full `./server` suite was first started with the
Podman test variables also set. From about five minutes in, 73 unrelated
tests answered `401 token is invalid or expired`. The same code passed when
the suite was run the documented way. Running the whole package with the
model-driven Podman tests enabled in the same process is not a supported
combination; why was not investigated.

No request went to OpenAI in this pass.

### Before a second supervised pilot

1. The owner's separate authorization, naming the new task. A second pilot is
   a new panel process, a new task and a new one-hour consent.
2. Rebuild the binary from the commit that contains this section and confirm
   its revision.
3. The account: still connected, still owned, both scopes, model still
   listed. The access token will have expired; the first request refreshes it.
4. Runner, proxy image, target and sandbox probe as in the first run; target
   log empty.
5. Know what the second run can show. If the response is a headerless stream,
   it is now read and the run proceeds to the questions of section 5. If it is
   not, the hold names the header, media type and body format, and the next
   step follows from them: `application/json` or `json` means the route did
   not stream and the request needs a change; `text/html` or `html` points to
   something in front of the API, not to ARTEX; `stream_start` names what the
   sniff did not accept.
6. Known gaps in the sniff, left as they are: a headerless body that starts
   with an SSE comment (`:`), an `id:` or `retry:` field, or a blank line is
   refused (`no_data_line`). The label would show it.
7. The use decision of section 5 is unchanged and is still the owner's.
