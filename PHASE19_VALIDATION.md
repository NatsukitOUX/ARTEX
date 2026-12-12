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

Not run in that pass: the frontend suites, `./db`, the sandbox package's own
Podman suite, the restart harness and `TestPhase18CArtexToolsShipped` /
`TestPhase18EModelBudgetShipped` (selected, but skipped by their own
environment gate). Section 7 runs `./db`, the restart harness and the two
shipped Phase 18 tests.

One run failed in that pass: the full `./server` suite, first started with
the Podman test variables also set, had 73 tests answer
`401 token is invalid or expired`. It was set aside then without an
explanation. Section 7 has the cause.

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

## 7. Follow-up: stream failures, test interference, second pilot preparation

No request went to OpenAI in this pass, no task was created, and task 1 was
not touched.

### Failures after the content-type check

The diagnostics of section 6 changed the code that decides whether a 200
response is read at all. Two tests were added to show that what comes after
that decision still fails closed, with the header present and with it absent:

| Test | What it shows |
| --- | --- |
| `chatgptplan` `TestProductionStreamStillFailsClosedAfterTheContentTypeCheck` (8 cases, each with and without the header: 16) | A malformed event after a valid first one; a stream that ends without `response.completed`; a stream of only its first event; a stream cut after a complete tool call; a stream cut inside a call's arguments; one line over the parser's limit; a stream over the total limit; `response.completed` with a failed status. Each: an error (`invalid_stream_event`, `interrupted_stream` or `stream`), one request, and no tool call released to the engine. |
| `chatgptplan` `TestProductionHeaderlessBodyCutInsideTheFirstEvent` | A headerless body that ends inside its first line is refused with `absent` / `missing` / `sse` / `line_not_terminated`. |

Both passed on the code of section 6 as committed; no production code
changed in this pass. Inference still succeeds only on a `response.completed`
event with a completed status, and the tool admission and dispatch checks of
sections 2 and 2a are untouched.

### The 73 token failures: cause

Finding: contamination of the test database by one test, not a regression in
the product and not an effect of Podman.

- The `server` tests of one `go test` process share one database
  (`<name>_server`). Most fixtures sign their session with `signJWT`, which
  is bound to password version 0, valid while no admin password is stored.
- `TestPhase19PilotSwitchShipped` runs only when `ARTEX_PHASE18_PANEL_BINARY`
  is set. It starts the built binary against that shared database and does
  first-run setup (`POST /api/auth/init`), which stores `auth.password_hash`
  and `auth.password_version = 1` there. Nothing removed them.
- From then on every fixture session (version 0) is answered
  `401 token is invalid or expired`: the answer is correct for the stored
  state.

Evidence:

| Check | Result |
| --- | --- |
| Fresh database, Podman variables set, `TestPhase19PilotSwitchShipped` then `TestProxyPoolActivateAPI` | first passes, second fails with the 401 |
| The same database afterwards, no Podman variables, `TestProxyPoolActivateAPI` alone | fails with the 401 |
| Another fresh database, `TestProxyPoolActivateAPI` alone | passes |
| `settings` of the first database | `auth.password_hash` set, `auth.password_version` = 1 |
| `settings` of the other | neither key |
| The failed run's log | the last "no admin password is set" line is at 16:51:27; the first failing test, `TestProxyPoolActivateAPI` (`proxy_pool_test.go`), is the first test file after `phase19_shipped_test.go` in the order Go runs them |

The Phase 18 shipped tests do the same setup, but run under their own second
gate (`ARTEX_PHASE17E`), which that run did not set. The documented
regressions never met the problem because they run the shipped tests by
selection on their own database.

### A second leftover, hidden by the first

With the password removed, the same combination did not fail: it stopped. The
suite produced nothing for 73 minutes and was interrupted with `SIGQUIT`; the
stack dump shows `TestRunIntentSweepLoopEmitsGateConstantFactAndOperatorHandoff`
waiting in `intercept.(*Interceptor).awaitDecision` for 33 minutes, under a
`Bash` call of its mock worker.

- `TestPhase18CArtexToolsShipped` uses the validation route in its
  ARTEX-tools mode, which creates the rule
  `plan validation HTTP approval (Bash)`: ask a human before every `Bash`
  call. Intercept rules are global to a database, and the rule has no
  timeout. Nothing removed it (it has been created this way since Phase 18C).
- The sweep test runs later in the same database; its worker calls `Bash`,
  the rule asks, and no one answers.
- In the earlier failed run the 401s made the later tests fail at once, so
  this was not reached.

Evidence: the interrupted run's database holds that rule, created at 18:34
local time; the database of the run without Podman variables does not. On the
interrupted run's database the sweep test alone times out in `awaitDecision`;
on the same database with only that rule deleted it passes in 3 seconds; on a
fresh database it passes.

In the product the rule is created only by the validation route, which is
absent unless the validation variable is set and answers 404 in pilot mode. A
pilot task's rule names `fixture_http_get`, a tool only pilot tasks have.

### Fix (tests only)

`forgetShippedPanelState` (`server/phase19_shipped_test.go`), called by the
shipped-panel helpers of Phase 18 and Phase 19 after first-run setup, removes
at the end of the test the two things a shipped panel leaves for every task:
the stored admin password and its version, and the `Bash` approval rule.

### Noise in the logs, not a failure

Runs with the Podman variables print `http: panic serving … handleKill`
lines (92 in the failed run, none without the variables). They come from the
fake runner of four passing tests
(`TestPlanDispatchWithoutAJournaledCallFailsClosed`,
`TestPhase19PilotPreparationSendsNothingAndChecksTheAccount`,
`TestPhase19PilotInterruptedGETIsNotRepeated`,
`TestPhase19PilotDispatchAdmitsOneGET`), which is built without a backend, so
a kill request reaches a nil backend (`sandbox/runner.go`, `rs.backend.Kill`)
and the HTTP server recovers. The real runner always has a backend. Left as
it is.

### Remaining uncertainty

- Two leftovers were found by running into them. There may be others between
  tests that only run with the Podman variables and tests that only run
  without a selection; the final run below is the evidence that none remains
  on this code, for this order of tests.
- The shipped tests' cleanup runs when the test ends. A test process killed
  in the middle leaves its database contaminated; such a database is to be
  dropped, not reused.
- Whether the first-event length defect of section 6 caused the live failure
  is still not known. Only a second live request can show it.

### Runs (2026-12-11, each suite on a fresh database)

| Suite | Result |
| --- | --- |
| `go vet ./chatgptplan ./server ./agent ./db`; `gofmt` | pass |
| `go test ./chatgptplan` | pass |
| `go test -race ./chatgptplan` | pass |
| `go test ./db` (full) | pass (288 s) |
| `go test -race ./db -run Plan` | pass |
| `./server` pilot selection (as in section 6) with rootless Podman and the rebuilt shipped binary | 16 pass |
| The same selection under `-race` | pass |
| `./server -run 'TestPhase16\|TestPhase17D\|TestPhase17E\|TestPhase18'` with Podman, the shipped binary and `ARTEX_PHASE17E=1` | 8 pass, including the 13 restart checkpoints, `TestPhase18CArtexToolsShipped` and `TestPhase18EModelBudgetShipped`; `TestPhase17EPanelChild` and `TestPhase18ABrowserFixture` skip by their own gates |
| `go test ./server` (full), only `ARTEX_PG_DSN` set | pass (372 s) |
| `go test ./server` (full) with the Podman variables, the shipped binary and `ARTEX_PHASE17E=1`: the combination that failed | first attempt, with the password cleanup only: hung, interrupted after 73 minutes (above). Second attempt, with both cleanups: pass, 1077 s, 923 tests pass, 0 fail, 44 skip, no 401 line |

The rows above the last were run before the `Bash` rule cleanup was added to
the helper; that helper is used only by the shipped-binary tests, all of
which are part of the last run. `go vet` was repeated after it. Not run: the
frontend suites and the sandbox package's own Podman suite; nothing they
cover changed.

### Second pilot: preparation procedure

Everything below is preparation; it sends nothing to the Responses endpoint.
Nothing in it was carried out in this pass. The live start is step 7 of
section 4 and needs the owner's separate authorization for the new task id.

The first pilot's environment is kept in `~/artex-pilot-19c` (mode 0700,
outside the repository): `run-runner.sh`, `run-panel.sh ordinary|pilot`,
`login.sh`, the database `artex_pilot19c` (a restored copy of the real
database, on the test PostgreSQL), the backup of the real database, the logs
and the target directory. The second pilot uses the same environment.

1. **Keep the evidence.** Do not drop or restore `artex_pilot19c`: it holds
   task 1 (held), its one model request row, its unused GET claim and the
   connected account. Copy `logs/` to `logs/run1/` before starting anything;
   the launchers append, they do not truncate. Keep the old binaries as
   `bin/artex-5851f5f3` and `bin/artex-runner-5851f5f3`.
2. **Rebuild from the latest commit**, with a clean tree:

   ```
   cd ~/ARTEX && git status --short        # empty
   go build -tags embedui -o ~/artex-pilot-19c/bin/artex ./cmd/artex
   go build -o ~/artex-pilot-19c/bin/artex-runner ./cmd/artex-runner
   go version -m ~/artex-pilot-19c/bin/artex | grep -E 'vcs.revision|vcs.modified|-tags'
   ```

   `vcs.revision` must be the head commit and `vcs.modified` false. The
   embedded UI is unchanged since the first pilot (no change under `web/`).
   Replacing the runner binary means stopping and restarting the runner
   (`run-runner.sh`); its code is unchanged since the first pilot, so keeping
   the running one is also acceptable if its revision is noted.
3. **Runner, proxy image, target.** Runner health `{"ok":true,"docker":true}`
   and 401 without its token; the proxy image is newer than
   `sandbox/proxy.go`; the target answers `PILOT_SYNTHETIC_BODY` at
   `http://192.168.122.1:18080/proof`; `logs/target-access.log` is empty
   (move any probe lines to the preflight file first). Repeat the sandbox
   probe of the first run: target reachable through the proxy, LAN, host and
   internet addresses refused, direct connection impossible.
4. **Account, in an ordinary start** (`run-panel.sh ordinary`; the log says
   no provider is configured and there is no pilot line). The session of the
   first run has expired: the owner runs `login.sh`, which keeps the token in
   a 0600 file. Then:
   - `GET /api/chatgpt-plan/accounts`: the account is listed for the panel
     user (an account owned by someone else or by no one is refused at the
     prepare with 403), scopes include `chatgpt.tokens.use.direct` and `resource.invoke`,
     `plan_enabled` true.
   - Refresh: the access token has expired. Listing the models
     (`GET /api/chatgpt-plan/accounts/{id}/models`) refreshes it; this
     contacts OpenAI's token and model-list endpoints, not the Responses
     endpoint, and is not a model request. Afterwards the credential's
     expiry is in the future, its revision is higher than before, and
     `gpt-5.6-luna` is in the list. A refresh that fails with a terminal
     error means the owner reconnects the account in the UI; ownership is
     never set by SQL.
   - Stop this panel.
5. **Pilot start** (`run-panel.sh pilot`): the log contains
   `PLAN LIVE PILOT MODE IS ON`; the validation route answers 404; no
   migration is applied (the database is already at 0044).
6. **Before preparing**, in the database: task 1 still held with its reason,
   model usage 1 of 3, GET claim unused, no row for a second task.
7. **Prepare the new task** as in step 6 of section 4, same profile, same
   target URL. Expect 201, a new task id (2), `started:false`,
   `max_model_requests:3` and the confirmation phrase for that id; a second
   prepare answers 409. Give the task's two directories to the sandbox user
   without opening them to everyone:

   ```
   mkdir -p data/tasks/2 data/egress-audit/2 && chmod 770 data/tasks/2 data/egress-audit/2
   setfacl -m u:110000:rwx data/tasks/2 data/egress-audit/2
   ```

   (110000 is container uid 10001 under this host's rootless mapping.)
8. **Preflight and stop.** The ten checks of the first run, for task 2: no
   response, tool call, admission, dispatch or hold rows; budget 3; scope
   `192.168.122.1/32`; approval rule on `fixture_http_get` set to ask; task 1
   unchanged; target log empty. Then wait for the owner. The consent lasts
   one hour from the prepare.

Not part of the preparation: the start call, any approval, the ordinary task
selector (it stays off: no general provider is configured and pilot mode
exposes only the two pilot routes).

### Second pilot preparation: GO or NO-GO

**GO for preparing the second pilot**, on the owner's word. This is not a
GO for a live request.

| Question | Answer |
| --- | --- |
| Are refused responses now explained? | Yes: header presence, media type, body format and stream start are in the log line and the hold reason, with no response content or credential (section 6). |
| Does a response that is not a valid stream still fail closed? | Yes, before and after the content-type check (sections 6 and 7). |
| Are tool admission and dispatch unchanged? | Yes; no change to them since section 2a, and the pilot tests pass. |
| Were the earlier test failures explained? | Yes: two leftovers in the shared test database, both reproduced, both removed by a test-only cleanup. No product defect. |
| Is task 1 preserved? | Yes: held, 1 of 3 requests used, GET claim unused, nothing retried. Database, logs and backup are in place. |
| Is the cause of the first live failure known? | No. One defect that produces exactly that refusal was fixed; whether it was the cause is unproven. |
| What can a second run cost? | At most 3 model requests and one GET of the synthetic target, as before. If the response is refused again, the run ends after one request with labels that say why. |

Open before a live start, and not decided here: the owner's authorization
for the new task id, and the use decision of section 5.

## 8. Second supervised live run (2026-12-12): requests accepted, GET awaiting the owner

The owner asked for a live test on 2026-12-12. The preparation of section 7
was carried out, then one task was started. Nothing was approved on the
owner's behalf.

### Preparation, as run

| Step | Result |
| --- | --- |
| Evidence kept | `logs/run1/` holds the first run's logs; old binaries kept as `bin/artex-5851f5f3` and `bin/artex-runner-5851f5f3`. |
| Rebuild | Panel (`-tags embedui`) and runner built from `43fb179d`, `vcs.modified=false`. |
| Runner | Restarted (it and the target had been stopped for low memory). Health `{"ok":true,"docker":true}`; 401 without the token. |
| Sandbox probe | Target through the proxy answers (404 on a probe path); lxcbr0, LAN and public addresses 403; direct connection refused. Probe lines moved to `logs/target-access.preflight2.log`. |
| Account | The stored session was still valid (the note in section 7 that it had expired was wrong), so no new login was needed. Account 3 listed, owned, both scopes, `plan_enabled`. Model list refreshed the token: revision 7 to 8, expiry in the future, `gpt-5.6-luna` listed. |
| Pilot start | `PLAN LIVE PILOT MODE IS ON`; validation route 404; no migration. |
| Task 1 before | Held, 1 request, GET claim unused. Its `updated_at` in `tasks` moves when a panel reloads it at start; status, hold and claim are unchanged. |
| Prepare | 201, **task id 4** (not 2: the id sequence had advanced), budget 3, `started:false`; a second prepare 409. Directories `data/tasks/4` and `data/egress-audit/4`, mode 770 with an ACL for uid 110000. |
| Preflight | No response, tool call, admission or dispatch row; approval rule on `fixture_http_get` is ask; target log empty. |

### The run

Start at 02:42:36 local time with the phrase for task 4.

| Request | Session | State | Tokens in / out |
| --- | --- | --- | --- |
| 1 | planner | completed | 5917 / 158 |
| 2 | planner | completed | 6140 / 28 |
| 3 | worker, intent 11 | completed | 4101 / 84 |

All three answered HTTP 200 and were accepted as streams ending in
`response.completed`; no `model response rejected` line was logged. The
planner called `add_intent` (completed); the worker called
`fixture_http_get` with `{"url":"http://192.168.122.1:18080/proof"}`, which
is recorded as `received`, not dispatched, and waits as pending approval 2
under the ask rule. There is no runner admission, no sandbox dispatch, and
the target log is empty: nothing has been executed.

### What this shows, and what it does not

- The live route works end to end up to the approval gate with the code of
  `43fb179d`: OAuth token, request shape, stream parsing, tool-call
  admission into the ask rule.
- The first run's refusal did not recur. The only relevant change between
  the two runs is the first-event sniff limit (4096 bytes raised to 2 MiB,
  section 6), and a first request of about 5900 input tokens makes a first
  event longer than 4096 bytes likely. That is consistent with the sniff
  having been the cause; it is not proof, because the first response's bytes
  were never kept.
- The budget of 3 is now used up (planner 2, worker 1). After an approval
  the GET can run, but the worker cannot send a fourth request to read its
  result; the task is expected to stop on the budget. A run that closes the
  loop needs a budget of at least 4, which is the owner's decision.

### State left running

Panel in pilot mode on 127.0.0.1:8787, runner, synthetic target. Pending
approval 2 has no timeout. Task 1 unchanged. The ordinary task selector is
still off.

### After the owner's approval (02:48)

The owner allowed approval 2 in the panel at 02:48:13.

| Check | Result |
| --- | --- |
| Admission and dispatch | One runner admission and one sandbox dispatch for task 4, intent 11; the pilot row's GET claim is set (02:48:13) with the tool call id and input digest. |
| Target | Exactly one line in `logs/target-access.log`: `GET /proof` 200 at 02:48:18. |
| Egress audit | One line in `data/egress-audit/4/egress.jsonl`: host 192.168.122.1, port 18080, allow, 21 bytes. |
| Tool result | `fixture_http_get` completed, dispatched once, not an error; result `PILOT_SYNTHETIC_BODY`. |
| End | 02:48:19: task 4 held, `the task has used its model request budget (3 of 3); the model was not asked again`. No fourth request. |
| Task 1 | Unchanged. |

So the whole chain ran once on the live route: model request, tool call,
human approval, sandboxed GET through the scoped proxy, result recorded.
What has not been shown live is the model reading a tool result, because the
budget ended first.

One defect seen in the panel: the held run was described as
`paused_on_reload` ("Restored the paused state on startup"), although the
panel had not restarted. `blockGuardedPlanTask` paused the engine with that
cause for every guarded hold. It now uses its own cause, `plan_guard_hold`,
which the engine treats as a pause like the others. Display only; the hold,
its reason and the absence of retries are unchanged. Checked with `go vet`,
the abort-cause test and the plan selection of the server suite (pass, fresh
database); no test asserts the new wording in the UI. The running pilot
panel still has the old binary.

## 9. Third supervised live run (2026-12-12): the loop closes, then stops on the budget

The owner asked for a run with a budget of 5. The pilot ceiling was a
constant of 3; it is now 5, with 3 still the budget when none is asked for
(`planPilotMaxModelRequests`, `planPilotDefaultModelRequests`). The limit
tests moved from 4 to 6. Panel rebuilt from `3bf27cbf` (`vcs.modified=false`),
restarted in pilot mode; tasks 1 and 4 reloaded held and unchanged.

Prepare: 201, **task id 5**, `max_model_requests:5`. Start at 02:53:06.

| Request | Session | Tokens in / out | What the model did |
| --- | --- | --- | --- |
| 1 | planner | 5953 / 166 | `add_intent` (intent 14) |
| 2 | planner | 6187 / 33 | text: intent dispatched |
| 3 | worker | 4157 / 76 | `fixture_http_get` on the target URL; approval 4 pending |
| 4 | worker | 4307 / 71 | after the result: "the response body was: `PILOT_SYNTHETIC_BODY`"; intent 14 done |
| 5 | planner | 6216 / 436 | text: "Goal #13 is met"; body restated; no further intent |

All five HTTP 200, all accepted, none rejected. The owner allowed approval 4
at 02:53:41; one admission, one dispatch, one egress audit line (allow, 21
bytes), one `GET /proof` in the target log at 02:53:47, tool result
`PILOT_SYNTHETIC_BODY`.

**New on the live route:** the model received a tool result and reported it
correctly (request 4), and the planner judged the goal met from it
(request 5).

### How it ended

The planner's last answer was text without a tool call. The engine counts
that as an empty planning round and retries once; the retry needed a sixth
request, the budget refused it, and the task was held at 02:53:59
(`model request budget (5 of 5)`; shown in the panel as `plan_guard_hold`,
the new cause). So the task did not reach a finished state by itself. In the
pilot the planner has only `add_intent` and `TodoWrite`, so it has no way to
declare the task done; with any budget the run ends on the budget or on the
empty-round retry. Open: whether the pilot planner should get a way to
finish, or an answer without a tool should end a pilot task.

### One request the records do not explain

The target log has a second line, `GET /proof` 200 at 02:54:28, 29 seconds
after task 5 was held. No ARTEX record matches it: no egress audit line
(the sandbox can only reach the target through the auditing proxy), no
dispatch, no admission, no tool call, no model request, no panel log line
in that minute. It came from the host itself, outside the sandbox, by an
unknown client (the target's log has no user agent). It was not sent by the
commands of this session. A browser opening the URL on this machine would
look exactly like this; that is a guess until the owner confirms it.

### State

Tasks 1, 4 and 5 held. Model requests in total: 1 + 3 + 5. Panel, runner,
target and the containers `artex-worker-4` and `artex-worker-5` left
running. The ordinary task selector is still off.

## 10. A pilot that delivered its GET now finishes

Decided by the owner after section 9: a pilot planner answer without new
work ends the task instead of being retried.

The planner asks the host before its one empty-round retry
(`Planner.SetEmptyRoundFinal`; unset for every other planner, so nothing
changes outside the pilot). The pilot's answer, `planPilotFinished`, uses
host records only and never the model's text:

- the single GET was claimed, dispatched and completed without error
  (`ChatGPTPlanPilotGETDelivered`), and the intent that made it is done;
- nothing is ready or running.

If so the task is set to done with the reason `pilot finished: the approved
GET ran once, its intent is done and the planner added no work`. In every
other case (GET never made, GET failed, worker not finished, database error)
the answer is no and the old path applies: one retry, then the budget. The
goal node itself is not marked proven; only the task status changes.

Against the records of the live runs the check answers: task 1 no, task 4
no (its worker never read the result), task 5 yes.

| Run (2026-12-12, fresh databases) | Result |
| --- | --- |
| `go vet ./agent ./server ./db` | pass |
| `TestPhase19PilotFinishesAfterTheResultPodman` (new; mock route, real engine, runner and Podman sandbox, budget 5) | pass: five requests, one GET, status done, not held |
| `TestPhase19PilotEndToEndPodman` (budget 3) | pass: still held at 3 of 3 |
| `go test ./agent` | ok |
| `go test ./db -run 'Plan|Pilot'` | ok |
| `./server` pilot and planner selection with the Podman variables | 34 pass, 1 skip, 0 fail |

Not run: the full server suite, the race detector, and the new test without
the change (to see it fail). **Not yet tried on the live route**; the running
pilot panel was built before this change.

## 11. Fourth supervised live run (2026-12-12): the cycle completes as done

### The request of 02:54:28: attributed

The second line in the target log of the third run was the owner's browser.
Chrome's download record has `http://192.168.122.1:18080/proof`, started
02:54:28, 21 bytes, saved as `~/Downloads/proof` (the target serves the file
without a text type, so it is downloaded and leaves no history visit). The
owner confirmed it. It was not made by ARTEX and does not touch the
one-GET rule: task 5 has one claim, one approval, one dispatch, one audit
line. Note kept in `~/artex-pilot-19c/investigation/`.

The three background processes of the third run (runner, target, panel)
ended in a clean system shutdown at 05:20; the machine was started again at
15:34. The test PostgreSQL container was stopped by the same shutdown and was
started again; the pilot database was intact.

### Changes before the run

- `2ef8cc9e`: the host's finish reason is recorded as a planner activity and
  says that no goal was proven, no finding was made and the goal stays open.
  The completion test asserts an open goal, no finding and that activity.
- `719b8e3b`: `TestPlanPilotGETDeliveredNeedsEveryRecord`: not a pilot, no
  claim, call still executing, call completed but never dispatched (with the
  intent open and then done) each answer no.

### Validation of `719b8e3b` (fresh database per run)

| Run | Result |
| --- | --- |
| `go vet` (`chatgptplan`, `server`, `agent`, `db`, `sandbox`) | pass |
| `go test ./chatgptplan`, and with `-race` | ok, ok |
| `go test ./agent` | ok |
| `go test ./db` | ok (263 s) |
| `go test -race ./db -run 'Plan|Pilot'` | ok |
| `go test ./sandbox` with `ARTEX_SANDBOX_DOCKER_TEST=1` and the Podman variables | 106 pass, 0 fail, 2 skip (Kubernetes) |
| `go test -race ./server`, pilot selection, Podman variables | 17 pass, 0 fail, no race report |
| `go test ./server` (full), Podman variables and shipped binaries | ok, 949 s: 924 pass, 0 fail, 44 skip, no token failure |
| Completion test with `-race` | pass |
| Completion test in a worktree without the `SetEmptyRoundFinal` line | **fail**: `the pilot was held instead of finishing after 5 model requests` |

Not run: the full server suite under the race detector, the frontend suites.

Side effect: the Podman suites remove worker containers on the shared
socket, and the exited containers `artex-worker-4` and `artex-worker-5` of
the earlier runs were removed with them. Their workspaces, audit files,
database rows and logs are untouched; the containers held nothing else.
Before another regression, containers to be kept must be set aside first.

### Preparation

Binaries rebuilt from `719b8e3b` (`vcs.modified=false`; older ones kept).
Logs copied to `logs/run3/`. Runner healthy, 401 without token; sandbox
probe as before (target only). Account 3 owned, both scopes, token refreshed
(revision 8 to 9), `gpt-5.6-luna` listed. Pilot mode on, validation route
404. Prepare: 201, **task id 6**, budget 5; second prepare 409. Preflight
rows all zero, tasks 1, 4, 5 held, target log empty.

### The run

Start 16:43:27.

| Request | Session | Tokens in / out | Result |
| --- | --- | --- | --- |
| 1 | planner | 5980 / 154 | `add_intent` (intent 17) |
| 2 | planner | 6200 / 29 | text: dispatched |
| 3 | worker | 4127 / 50 | `fixture_http_get`; approval 6 pending |
| 4 | worker | 4247 / 86 | "Response body: `PILOT_SYNTHETIC_BODY`"; intent 17 done |
| 5 | planner | 6270 / 196 | "Goal #16 is met"; no new work |

Five requests, five accepted, none rejected, no sixth. The owner allowed
approval 6 at 16:44:46: one claim, one admission, one dispatch, one audit
line (allow, 21 bytes), one `GET /proof` 200 in the target log at 16:44:52,
tool result `PILOT_SYNTHETIC_BODY`, not an error.

At 16:45:02 the planner's answer without work was not retried: the host
check answered yes and the task was set to **done**. No hold, no recovery
block.

### Does the record support done?

| Record | Value |
| --- | --- |
| GET claim | set, intent 17, the worker's tool call id |
| Tool call | `completed`, `dispatched`, one attempt, `result_is_error` false |
| Intent 17 | `done` |
| Ready or running intents | 0 |
| `ChatGPTPlanPilotGETDelivered` over all pilots | task 1 no, task 4 no, task 5 yes, task 6 yes |
| Goal 16 | still `open` |
| Findings | 0 |
| Activity | the finish reason, once, saying no goal was proven |

So done means the planner, worker, approval, sandbox, result and completion
cycle ran to its end on the live route. It is not a statement about a
security objective.

One wording left as it is: the engine's log line for any finished task reads
`judged all goals met:` before the reason, so the pilot's line says both
that and "No goal was proven". The log prefix is generic; the stored reason
and the goal state are the record.

### State

Tasks 1, 4, 5 held; task 6 done. 14 live model requests in total (1, 3, 5,
5). Panel in pilot mode, runner, target and `artex-worker-6` left running.
The ordinary task selector is off.

## 12. Closeout

Summary, closing state and the Phase 20 plan: `PHASE19_CLOSEOUT.md`. After
the fourth run the evidence of task 6 was captured to
`~/artex-pilot-19c/evidence/task6/` (39 files, checksum manifest, database
dump without credential rows) and the pilot panel, runner, target and
`artex-worker-6` were stopped. No further model request was sent.
