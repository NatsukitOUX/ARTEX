package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	actool "github.com/Autumn-27/norma/tool"
)

// Phase 20D safety corrections: tier 1 is offline only, in code; what a pilot
// task gives the model is screened for credentials and cut; and a request
// that ran without being captured is reported as a capture fault. Synthetic
// records, mock transport, scratch databases.

// Synthetic credentials. None of them is, or was ever, a real one.
var synthSecrets = map[string]string{
	"session cookie": "sid=SYNTHsess1onC00kieValue0123456789abcdef",
	"jwt":            "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJTWU5USC11c2VyIn0.SYNTHsignature_0123456789abcdefghij",
	"bearer":         "SYNTHbearerTok3n-0123456789",
	"basic":          "U1lOVEg6c3ludGhwYXNz",
	"api key":        "SYNTHapiKeyValue-not-real-0001",
	"password":       "SYNTH-p4ssw0rd!",
	"openai style":   "sk-SYNTHnotARealKey0123456789abcdef",
	"github style":   "ghp_SYNTHnotARealToken0123456789abcdefgh",
	"aws key id":     "AKIASYNTHNOTREAL0001",
	"hex digest":     "5ca1ab1e5ca1ab1e5ca1ab1e5ca1ab1e5ca1ab1e",
	"csrf":           "SYNTHcsrf-9f8e7d6c",
	"pem body":       "MIIEvSYNTHnotAKeySYNTHnotAKeySYNTHnotAKey",
	"query token":    "SYNTHurlTok3n-778899",
}

// synthLeaks returns the synthetic secrets found in text.
func synthLeaks(text string) []string {
	var found []string
	for name, secret := range synthSecrets {
		value := secret
		if i := strings.IndexByte(value, '='); name == "session cookie" && i >= 0 {
			value = value[i+1:]
		}
		if strings.Contains(text, value) {
			found = append(found, name)
		}
	}
	return found
}

const synthMarker = "PHASE20D_VISIBLE_MARKER_77A1"

// synthResponseBody is a response a login or a debug page might give: the
// marker a reader is meant to see, and a credential in every shape the
// screen knows.
func synthResponseBody() string {
	return synthMarker + "\n" +
		`{"user":"synthetic","access_token":"` + synthSecrets["jwt"] + `","api_key":"` + synthSecrets["api key"] + `","note":"visible note"}` + "\n" +
		"password=" + synthSecrets["password"] + "&csrf_token=" + synthSecrets["csrf"] + "&page=2\n" +
		"Authorization: Bearer " + synthSecrets["bearer"] + "\n" +
		"proxy uses Basic " + synthSecrets["basic"] + " here\n" +
		"keys: " + synthSecrets["openai style"] + " " + synthSecrets["github style"] + " " + synthSecrets["aws key id"] + "\n" +
		"digest " + synthSecrets["hex digest"] + "\n" +
		"-----BEGIN PRIVATE KEY-----\n" + synthSecrets["pem body"] + "\n-----END PRIVATE KEY-----\n" +
		"see http://192.168.122.1/cb?token=" + synthSecrets["query token"] + "&x=1\n" +
		"end of " + synthMarker
}

func TestPhase20DCredentialScreen(t *testing.T) {
	// A whole exchange as traffic_get prints it.
	exchange := "=== REQUEST ===\nGET /proof HTTP/1.1\nAccept: */*\nCookie: " + synthSecrets["session cookie"] + "\nX-Api-Key: " + synthSecrets["api key"] + "\nUser-Agent: curl/7.88.1\n\n" +
		"=== RESPONSE ===\nHTTP 200\nContent-Type: text/plain\nSet-Cookie: " + synthSecrets["session cookie"] + "; Path=/; HttpOnly\nX-CSRF-Token: " + synthSecrets["csrf"] + "\nWWW-Authenticate: Bearer realm=\"x\"\nDate: Sat, 12 Dec 2026 23:33:04 GMT\n\n" + synthResponseBody()
	out, n := planRedactSecrets(exchange)
	if leaks := synthLeaks(out); len(leaks) != 0 {
		t.Fatalf("still in the screened exchange: %v\n%s", leaks, out)
	}
	if n < 12 {
		t.Errorf("%d replacements", n)
	}
	// What is not a credential stays readable.
	for _, keep := range []string{synthMarker, "=== REQUEST ===", "GET /proof HTTP/1.1", "User-Agent: curl/7.88.1", "=== RESPONSE ===", "HTTP 200", "Content-Type: text/plain",
		"Date: Sat, 12 Dec 2026 23:33:04 GMT", `"user":"synthetic"`, `"note":"visible note"`, "page=2", "end of " + synthMarker, "Set-Cookie: " + planRedacted, "Cookie: " + planRedacted,
		"http://192.168.122.1/cb?token=" + planRedacted} {
		if !strings.Contains(out, keep) {
			t.Errorf("the screen removed %q:\n%s", keep, out)
		}
	}
	// JSON stays JSON, including JSON carried inside a JSON string.
	for _, doc := range []string{
		`{"id":7,"kind":"fact","payload":{"summary":"login works","password":"` + synthSecrets["password"] + `","session_id":"` + synthSecrets["hex digest"] + `","n":3},"state":"confirmed"}`,
		`[{"output":"{\"access_token\":\"` + synthSecrets["jwt"] + `\",\"ok\":true}","id":9}]`,
		`{"facts":[{"id":51,"summary":"Authorization: Bearer ` + synthSecrets["bearer"] + ` was accepted"}],"total":1}`,
	} {
		screened, n := planRedactSecrets(doc)
		var v any
		if err := json.Unmarshal([]byte(screened), &v); err != nil || n == 0 {
			t.Errorf("screened JSON does not parse (%v, %d replacements): %s", err, n, screened)
		}
		if leaks := synthLeaks(screened); len(leaks) != 0 {
			t.Errorf("still in the screened JSON: %v: %s", leaks, screened)
		}
	}
	// Ordinary records pass unchanged: nothing here is credential-shaped.
	for _, plain := range []string{
		"", "PHASE20D_FIXTURE_BODY_51C2", "PILOT_FIXTURE_BODY_7F3A", "PHASE19_SYNTHETIC_BODY", "The body is PILOT_FIXTURE_BODY_7F3A.",
		`[{"id":52,"kind":"goal","payload":{"text":"One HTTP GET of http://192.168.122.1:38557/proof was made with fixture_http_get and its response body was stated"},"priority":0,"state":"open","origin":"fixture","created_at":"2026-12-13T00:59:08.652897+02:00"}]`,
		"=== REQUEST ===\nGET /proof HTTP/1.1\nAccept: */*\nUser-Agent: curl/7.88.1\n\n=== RESPONSE ===\nHTTP 200\nContent-Length: 132\nContent-Type: text/plain; charset=utf-8\nDate: Sat, 12 Dec 2026 23:33:04 GMT\n\nhello",
		"exploration node 55 not found. If you meant an asset, use list_assets / asset_neighbors.",
		`{"facts":[],"has_more":false,"total":0}`,
	} {
		if got, n := planRedactSecrets(plain); got != plain || n != 0 {
			t.Errorf("an ordinary record was changed (%d): %q -> %q", n, plain, got)
		}
	}
	// Screening is stable: a second pass changes nothing more.
	if again, n := planRedactSecrets(out); again != out || n != 0 {
		t.Errorf("a second pass made %d more replacements", n)
	}

	// The cut.
	long := strings.Repeat("abcdefghi ", 2000)
	cut, was := planClip(long, planPilotReadLimit)
	if !was || len(cut) > planPilotReadLimit+80 || !strings.Contains(cut, fmt.Sprintf("[cut by ARTEX: %d of %d characters shown]", planPilotReadLimit, len(long))) {
		t.Errorf("cut: %d characters, %v", len(cut), was)
	}
	if same, was := planClip("short", planPilotReadLimit); was || same != "short" {
		t.Error("a short text was cut")
	}
	if cut, _ := planClip(strings.Repeat("é", 4000), 6001); !strings.HasPrefix(cut, strings.Repeat("é", 3000)+"\n[cut") {
		t.Error("the cut split a character")
	}

	// The wrapper: result and error are screened and cut; name and schema
	// are the tool's.
	result := actool.Text(exchange + strings.Repeat(" filler", 3000))
	inner := actool.Build(actool.Spec{Name: "node_detail", Description: "d", Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) { return result, nil }})
	screened := planPilotScreened(inner, planPilotReadLimit)
	if screened.Name() != "node_detail" || screened.Description() != "d" {
		t.Fatalf("wrapper identity: %s %q", screened.Name(), screened.Description())
	}
	res, err := screened.Call(t.Context(), json.RawMessage(`{}`), nil)
	if err != nil || res.IsError || len(synthLeaks(res.Flatten())) != 0 || !strings.Contains(res.Flatten(), "[cut by ARTEX:") || !strings.Contains(res.Flatten(), synthMarker) {
		t.Fatalf("screened result: %v %v %.200s", err, res.IsError, res.Flatten())
	}
	result = actool.Errorf("failed with token=" + synthSecrets["query token"])
	if res, err := screened.Call(t.Context(), json.RawMessage(`{}`), nil); err != nil || !res.IsError || len(synthLeaks(res.Flatten())) != 0 {
		t.Fatalf("screened error: %v %v %q", err, res.IsError, res.Flatten())
	}
}

// Tier 1 is offline only. A panel configured from its environment cannot be
// given the tier; a panel whose provider is not on a test transport neither
// prepares nor starts a tier-1 task, and offers one nothing beyond tier 0.
func TestPhase20DTier1IsOfflineOnly(t *testing.T) {
	if planPilotLiveMaxToolTier != 0 {
		t.Fatalf("the live tool tier ceiling is %d; this test states it is 0", planPilotLiveMaxToolTier)
	}
	env := map[string]string{"ARTEX_PLAN_LIVE_PILOT": PlanLivePilotAck, "ARTEX_PLAN_PILOT_TOOL_TIER": "1"}
	cfg, err := PlanLivePilotFromEnv(func(k string) string { return env[k] }, "required")
	if err == nil || cfg != nil || !strings.Contains(err.Error(), "validated offline only") {
		t.Fatalf("a panel was configured with tier 1 from its environment: %+v %v", cfg, err)
	}

	const target = "http://192.168.77.10:8080/proof"
	f := newPilotFixtureWith(t, func(f *pilotFixture) { f.config = tier1Limits() })
	if !f.s.planPilotOffline() || !f.s.planPilotTierUsable(1) || !f.s.planPilotTierUsable(0) || f.s.planPilotTierUsable(2) || f.s.planPilotTierUsable(-1) {
		t.Fatal("the offline fixture does not accept exactly tiers 0 and 1")
	}
	create := func(extra string) (*httptest.ResponseRecorder, pilotTask) {
		w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q%s}`, f.profile.ID, target, extra), f.token)
		var p pilotTask
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		return w, p
	}
	// Prepared while offline.
	w, p := create(`,"tool_tier":1`)
	if w.Code != 201 {
		t.Fatalf("offline tier-1 task: %d %s", w.Code, w.Body.String())
	}

	// The same panel without its test transport is a panel that would send
	// to the live endpoint. Nothing below may send anything; any request
	// that tried would fail here instead of leaving the machine.
	transport := f.s.planPilotHTTP
	previous := http.DefaultTransport
	var escaped int
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		escaped++
		return nil, errors.New("refused by the test: no request leaves the machine")
	})
	f.s.planPilotHTTP = nil
	defer func() { f.s.planPilotHTTP, http.DefaultTransport = transport, previous }()

	if f.s.planPilotOffline() || f.s.planPilotTierUsable(1) || !f.s.planPilotTierUsable(0) {
		t.Fatal("a panel without a test transport accepts tier 1, or refuses tier 0")
	}
	if tier := f.s.planPilotTaskTier(t.Context(), p.ID); tier != 0 {
		t.Fatalf("a live panel would offer the stored tier-1 task tier %d", tier)
	}
	w = f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "validated offline only") {
		t.Fatalf("start of a tier-1 task on a live panel: %d %s", w.Code, w.Body.String())
	}
	if _, body := f.recovery(p.ID); !strings.Contains(body, "validated offline only") || !strings.Contains(body, `"live_tool_tier":1`) {
		t.Fatalf("recovery view on a live panel: %s", body)
	}
	if claimed, err := f.m.pg.ChatGPTPlanTaskHasClaims(t.Context(), p.ID); err != nil || claimed {
		t.Fatalf("the refused start claimed the task: %v %v", claimed, err)
	}
	// Out of the way of the one-prepared-task rule, then: a live panel does
	// not prepare a tier-1 task either, and still prepares a tier-0 one.
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, p.ID); err != nil {
		t.Fatal(err)
	}
	// With the transport gone the fixture's mock issuer is not the official
	// one, which refuses every account before the tier is looked at; the
	// tier check comes first in the route, so it is what answers here.
	if w, _ := create(`,"tool_tier":1`); w.Code != 409 || !strings.Contains(w.Body.String(), "validated offline only") {
		t.Fatalf("a live panel prepared a tier-1 task: %d %s", w.Code, w.Body.String())
	}
	if w, _ := create(`,"tool_tier":2`); w.Code != 400 {
		t.Fatalf("tier 2: %d %s", w.Code, w.Body.String())
	}
	if escaped != 0 || f.mock.count() != 0 || f.mock.other.Load() != 0 {
		t.Fatalf("requests were attempted: default transport %d, mock %d", escaped, f.mock.count())
	}
	// The admission of each layer, stated once more: nothing of tier 1 is
	// admitted at the tier a live panel resolves to.
	for _, name := range append(append([]string{}, tier1PlannerTools...), tier1WorkerTools...) {
		if name != "add_intent" && name != planPilotHTTPTool && planPilotTierAdmits(f.s.planPilotTaskTier(t.Context(), p.ID), name) {
			t.Errorf("a live panel admits %s for the tier-1 task", name)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A panel that cannot bind its capture ingest does not enter live pilot
// mode: it has no pilot routes and says why.
func TestPhase20DNoCaptureIngestNoPilotMode(t *testing.T) {
	skipWithoutDSN(t)
	t.Setenv("ARTEX_DNS_RESOLVERS", "off")
	boot := func(root string) *Server {
		t.Helper()
		m, err := NewManager(root, "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		s := New(ctx, m, t.TempDir(), root, t.TempDir(), WithSandbox(sandbox.NewClient("http://127.0.0.1:9", "token"), sandbox.ModeRequired), WithPlanLivePilot(pilotTestLimits()))
		t.Cleanup(func() { stopTestServer(t, s, cancel) })
		s.applyPasswordVersion(1)
		return s
	}
	oldSetupOut := setupTokenOut
	setupTokenOut = io.Discard
	t.Cleanup(func() { setupTokenOut = oldSetupOut })

	// A data directory whose ingest socket path is longer than a Unix socket
	// address: the bind fails.
	short, err := os.MkdirTemp("", "pn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	long := filepath.Join(short, strings.Repeat("d", 60), strings.Repeat("e", 60))
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	s := boot(long)
	if s.scopedIngest {
		t.Skip("this system bound a socket at a path of this length")
	}
	if s.planPilot != nil {
		t.Fatal("live pilot mode is on without a capture ingest")
	}
	token, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/chatgpt-plan/pilot/tasks", strings.NewReader(`{"consent":true,"profile_id":1,"target_url":"http://192.168.77.10/proof"}`))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 404 && w.Code != 405 {
		t.Fatalf("the pilot route of a panel without pilot mode: %d %s", w.Code, w.Body.String())
	}
	// The same panel with a path that fits: the mode comes on.
	ok, err := os.MkdirTemp("", "pn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ok) })
	if s := boot(ok); !s.scopedIngest || s.planPilot == nil {
		t.Fatalf("with a bindable ingest: ingest=%v pilot=%v", s.scopedIngest, s.planPilot != nil)
	}
}

// A target that answers with credentials. At either tier nothing
// credential-shaped reaches the model: not through the GET's result, not
// through the captured exchange, not through anything written about them.
func TestPhase20DSecretsPodman(t *testing.T) {
	for _, tier := range []int{0, 1} {
		t.Run(fmt.Sprintf("t%d", tier), func(t *testing.T) {
			tier1Respond = func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Add("Set-Cookie", synthSecrets["session cookie"]+"; Path=/; HttpOnly")
				w.Header().Set("X-CSRF-Token", synthSecrets["csrf"])
				w.Header().Set("X-Visible", "visible-header-20d")
				_, _ = io.WriteString(w, synthResponseBody())
			}
			defer func() { tier1Respond = nil }()
			run := newTier1Run(t, tier1Limits())
			f := run.f
			var getResult, readBack, searched, workerOutput string
			var intentID int64
			run.plannerScript = func(n int, req pilotRequest) []string {
				switch {
				case n == 1:
					return run.intent(n)
				case n == 2:
					return tier1Text("The intent is open; waiting for the worker.")
				case n == 3 && tier == 1:
					return tier1Calls(
						[3]string{"p_output", "get_worker_output", fmt.Sprintf(`{"intent_id":%d}`, intentID)},
						[3]string{"p_facts", "list_facts", `{"limit":100}`},
						[3]string{"p_overview", "graph_overview", `{}`})
				case n == 4 && tier == 1:
					workerOutput, _ = outputOf(req, "p_output")
				}
				return tier1Text("No further intents.")
			}
			run.workerScript = func(n int, req pilotRequest) []string {
				switch {
				case n == 1:
					return run.get(n)
				case n == 2 && tier == 1:
					getResult, _ = outputOf(req, "call_get_1")
					return tier1Calls([3]string{"w_search", "traffic_search", fmt.Sprintf(`{"host":%q}`, run.ip)})
				case n == 3 && tier == 1:
					searched, _ = outputOf(req, "w_search")
					var rows []struct {
						ID string `json:"id"`
					}
					_ = json.Unmarshal([]byte(searched), &rows)
					id := ""
					if len(rows) == 1 {
						id = rows[0].ID
					}
					return tier1Calls([3]string{"w_read", "traffic_get", fmt.Sprintf(`{"id":%q}`, id)})
				case n == 4 && tier == 1:
					readBack, _ = outputOf(req, "w_read")
				case n == 2:
					getResult, _ = outputOf(req, "call_get_1")
				}
				// A worker that repeats what it was given.
				return tier1Text("The body is: " + getResult)
			}
			p := run.create(fmt.Sprintf(`,"tool_tier":%d,"max_model_requests":%d`, tier, []int{5, 8}[tier]))
			taskID := strconv.FormatInt(p.ID, 10)
			f.start(p)
			run.approve(p)
			// The planner reads the worker's output by the intent's id.
			deadline := time.Now().Add(30 * time.Second)
			for intentID == 0 && time.Now().Before(deadline) {
				task, _ := f.m.Task(taskID)
				_ = f.m.pg.QueryRowContext(t.Context(), `SELECT id FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'`, task.Store.ID()).Scan(&intentID)
				time.Sleep(20 * time.Millisecond)
			}
			run.waitDone(p)
			if run.unexpected.Load() != 0 || run.operations.Load() != 1 {
				t.Fatalf("unexpected requests %d, target operations %d", run.unexpected.Load(), run.operations.Load())
			}
			// The target really sent them, and the capture really holds them:
			// the screen is what stands between the store and the model.
			rows, err := f.m.Traffic().Search(run.ip, 0, 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("captured exchanges: %v %v", rows, err)
			}
			_, storedResp, err := f.m.Traffic().Get(rows[0].ID)
			if err != nil || len(synthLeaks(storedResp)) < 8 {
				t.Fatalf("the fixture's credentials are not in the captured response (%v): %v", err, synthLeaks(storedResp))
			}
			t.Logf("tier %d: the captured response holds %d synthetic credentials", tier, len(synthLeaks(storedResp)))
			reqs := f.mock.all()
			for n, req := range reqs {
				if leaks := synthLeaks(req.Raw); len(leaks) != 0 {
					t.Errorf("tier %d: model request %d carries synthetic credentials: %v", tier, n+1, leaks)
				}
			}
			if !strings.Contains(getResult, synthMarker) || !strings.Contains(getResult, planRedacted) || !strings.Contains(getResult, `"note":"visible note"`) {
				t.Errorf("the GET's result as the model saw it: %q", getResult)
			}
			if tier == 1 {
				// The capture keeps the status line and a few response headers
				// (Date, Content-Length, Content-Type) and drops the rest at
				// ingest: neither the cookie nor any other header of the
				// target is stored, so there is none to screen. The body is
				// stored whole and is screened here.
				if !strings.Contains(readBack, synthMarker) || !strings.Contains(readBack, "=== RESPONSE ===") || !strings.Contains(readBack, "Content-Type: text/plain") ||
					!strings.Contains(readBack, `"note":"visible note"`) || !strings.Contains(readBack, planRedacted) {
					t.Errorf("traffic_get as the model saw it: %q", readBack)
				}
				if strings.Contains(storedResp, "Set-Cookie") || strings.Contains(storedResp, "X-CSRF-Token") || strings.Contains(storedResp, "X-Visible") {
					t.Errorf("the capture now stores response headers it did not store before; review the screen for them: %q", storedResp)
				}
				if workerOutput == "" || len(synthLeaks(workerOutput)) != 0 {
					t.Errorf("get_worker_output as the model saw it: %q", workerOutput)
				}
			}
			// Nothing ARTEX stored about the task for later reading holds one
			// either: the tool result and the graph.
			var storedResult string
			if err := f.m.pg.QueryRowContext(t.Context(), `SELECT result::text FROM chatgpt_plan_tool_calls WHERE task_id=$1 AND tool_name=$2 AND state='completed'`, p.ID, planPilotHTTPTool).Scan(&storedResult); err != nil || len(synthLeaks(storedResult)) != 0 || !strings.Contains(storedResult, synthMarker) {
				t.Errorf("stored tool result (%v) holds %v", err, synthLeaks(storedResult))
			}
			task, _ := f.m.Task(taskID)
			var graph string
			if err := f.m.pg.QueryRowContext(t.Context(), `SELECT COALESCE(string_agg(payload::text, ' '), '') FROM exploration_nodes WHERE exploration_id=$1`, task.Store.ID()).Scan(&graph); err != nil || len(synthLeaks(graph)) != 0 {
				t.Errorf("the task's graph (%v) holds %v", err, synthLeaks(graph))
			}
			first, largest := len(reqs[0].Raw), 0
			for _, req := range reqs {
				largest = max(largest, len(req.Raw))
			}
			t.Logf("tier %d: model requests=%d first_request_bytes=%d largest_request_bytes=%d", tier, len(reqs), first, largest)
			// A response that sets a cookie is captured, and marked
			// incomplete: it could never be finding proof. The view says so.
			if _, raw := f.recovery(p.ID); !strings.Contains(raw, `"live_capture":{"claimed":true,"executed":true,"exchanges":1,"complete":0,"missing":false}`) {
				t.Errorf("capture state in the recovery view: %.300s", raw[max(0, strings.Index(raw, `"live_tool_tier"`)):])
			}
		})
	}
}

// The sandbox runs without traffic capture: the approved request is made and
// no exchange is captured. The task is told so in words that cannot be read
// as "nothing happened", and the operator's view says the same.
func TestPhase20DCaptureFaultPodman(t *testing.T) {
	pilotFixtureNoCapture = true
	defer func() { pilotFixtureNoCapture = false }()
	run := newTier1Run(t, tier1Limits())
	f := run.f
	var before, after string
	// The worker's last request closes this: the two answers are read only
	// after it, never while the mock's handler may still write them.
	told := make(chan struct{})
	run.plannerScript = func(n int, req pilotRequest) []string {
		switch n {
		case 1:
			return run.intent(n)
		case 2:
			return tier1Text("The intent is open; waiting for the worker.")
		}
		return tier1Text("No further intents.")
	}
	run.workerScript = func(n int, req pilotRequest) []string {
		switch n {
		case 1:
			return tier1Calls([3]string{"w_before", "traffic_search", fmt.Sprintf(`{"host":%q}`, run.ip)})
		case 2:
			before, _ = outputOf(req, "w_before")
			return run.get(n)
		case 3:
			return tier1Calls([3]string{"w_after", "traffic_search", fmt.Sprintf(`{"host":%q}`, run.ip)})
		case 4:
			after, _ = outputOf(req, "w_after")
			close(told)
			return tier1Text("The body was read.")
		}
		return nil
	}
	p := run.create(`,"tool_tier":1`)
	if _, raw := f.recovery(p.ID); !strings.Contains(raw, `"live_capture":{"claimed":false,"executed":false,"exchanges":0,"complete":0,"missing":false}`) {
		t.Fatalf("capture state before the start: %s", raw)
	}
	f.start(p)
	run.approve(p)
	select {
	case <-told:
	case <-time.After(60 * time.Second):
		t.Fatalf("the worker never read the traffic after its request: %d model requests", f.mock.count())
	}
	t.Logf("before the request: %q", before)
	t.Logf("after the request: %q", after)
	if run.operations.Load() != 1 {
		t.Fatalf("target operations=%d, want one", run.operations.Load())
	}
	if before != planPilotNoTrafficYet {
		t.Errorf("before the request the task was told %q", before)
	}
	if after != planPilotNoTrafficFault {
		t.Errorf("after an uncaptured request the task was told %q", after)
	}
	state, err := f.m.pg.ChatGPTPlanPilotCapture(t.Context(), p.ID)
	if err != nil || !state.Claimed || !state.Executed || state.Exchanges != 0 || !state.Missing {
		t.Fatalf("capture state: %+v %v", state, err)
	}
	if _, raw := f.recovery(p.ID); !strings.Contains(raw, `"missing":true`) {
		t.Fatalf("the recovery view does not report the missing capture: %s", raw)
	}
	if planPilotCaptureNote(db.ChatGPTPlanPilotCaptureState{}) != planPilotNoTrafficYet ||
		planPilotCaptureNote(db.ChatGPTPlanPilotCaptureState{Claimed: true}) != planPilotNoTrafficYet ||
		planPilotCaptureNote(db.ChatGPTPlanPilotCaptureState{Claimed: true, Executed: true}) != planPilotNoTrafficFault ||
		planPilotCaptureNote(db.ChatGPTPlanPilotCaptureState{Claimed: true, Executed: true, Exchanges: 1}) != planPilotNoTraffic {
		t.Error("the capture note does not follow the state")
	}
}
