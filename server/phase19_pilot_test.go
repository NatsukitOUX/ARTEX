package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/google/uuid"
)

// Phase 19: the production Responses provider, driven by the real engine in
// plan live pilot mode, against a local mock. The provider is never given the
// mock's address: the test transport carries requests addressed to
// https://api.openai.com/v1/responses to the mock and fails the test for a
// request addressed anywhere else. No test here contacts OpenAI.

func TestPlanLivePilotModeIsOffUnlessAcknowledged(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	if cfg, err := PlanLivePilotFromEnv(env(), sandbox.ModeRequired); cfg != nil || err != nil {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	if cfg, err := PlanLivePilotFromEnv(env(), sandbox.ModeOff); cfg != nil || err != nil {
		t.Fatalf("default without sandbox: %+v %v", cfg, err)
	}
	if cfg, err := PlanLivePilotFromEnv(env("ARTEX_PLAN_LIVE_PILOT", PlanLivePilotAck), sandbox.ModeRequired); cfg == nil || err != nil {
		t.Fatalf("on: %+v %v", cfg, err)
	}
	refused := map[string][]string{
		"1":                                {"ARTEX_PLAN_LIVE_PILOT", "1"},
		"true":                             {"ARTEX_PLAN_LIVE_PILOT", "true"},
		"validation's value":               {"ARTEX_PLAN_LIVE_PILOT", PlanValidationAck},
		"case":                             {"ARTEX_PLAN_LIVE_PILOT", strings.ToUpper(PlanLivePilotAck)},
		"trailing space":                   {"ARTEX_PLAN_LIVE_PILOT", PlanLivePilotAck + " "},
		"with validation mode":             {"ARTEX_PLAN_LIVE_PILOT", PlanLivePilotAck, "ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", "http://127.0.0.1:4010/v1/responses"},
		"with a stray validation variable": {"ARTEX_PLAN_LIVE_PILOT", PlanLivePilotAck, "ARTEX_PLAN_VALIDATION", "x"},
	}
	for name, kv := range refused {
		if cfg, err := PlanLivePilotFromEnv(env(kv...), sandbox.ModeRequired); err == nil || cfg != nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, mode := range []string{sandbox.ModeOff, "", "auto"} {
		if cfg, err := PlanLivePilotFromEnv(env("ARTEX_PLAN_LIVE_PILOT", PlanLivePilotAck), mode); err == nil || cfg != nil {
			t.Errorf("sandbox mode %q: accepted", mode)
		}
	}
	// The validation switch does not turn the pilot on, and no mock endpoint
	// variable exists for the pilot.
	if cfg, _ := PlanLivePilotFromEnv(env("ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", "http://127.0.0.1:4010/v1/responses"), sandbox.ModeRequired); cfg != nil {
		t.Fatal("validation mode switched the pilot on")
	}
	if cfg, _ := PlanLivePilotFromEnv(env("ARTEX_PLAN_LIVE_PILOT_URL", "http://127.0.0.1:1/v1/responses", "ARTEX_PLAN_LIVE_PILOT_MOCK_URL", "http://127.0.0.1:1/v1/responses"), sandbox.ModeRequired); cfg != nil {
		t.Fatal("an endpoint variable switched the pilot on")
	}
}

// With the mode off, which is every ordinary start, the pilot routes do not
// exist and no provider for the live route can be bound.
func TestPlanLivePilotOffLeavesNoRoute(t *testing.T) {
	f := newPlanOpFixture(t)
	if f.s.planPilot != nil {
		t.Fatal("pilot mode is on by default")
	}
	for _, path := range []string{"/api/chatgpt-plan/pilot/tasks", "/api/chatgpt-plan/pilot/tasks/1/start"} {
		w := f.do("POST", path, `{"consent":true,"profile_id":1,"target_url":"http://192.0.2.10/"}`, f.token)
		if w.Code != 404 && w.Code != 405 {
			t.Fatalf("%s with the mode off: %d %s", path, w.Code, w.Body.String())
		}
	}
	r := httptest.NewRequest("POST", "/x", nil)
	r.Header.Set("Authorization", "Bearer "+f.token)
	if err := f.s.bindPlanPilot(r, uuid.New(), 1); err == nil {
		t.Fatal("a live provider was bound with the mode off")
	}
}

// pilotMock is the mock plan route plus the mock OAuth token endpoint.
type pilotMock struct {
	t        *testing.T
	mu       sync.Mutex
	requests []pilotRequest
	other    atomic.Int32
	refresh  atomic.Int32
	handler  func(seq int, req pilotRequest, w http.ResponseWriter)
}

type pilotRequest struct {
	Bearer string
	Raw    string
	Tools  []string
	Input  []map[string]any
	Body   map[string]any
}

func (m *pilotMock) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *pilotMock) all() []pilotRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]pilotRequest(nil), m.requests...)
}

func (r pilotRequest) offers(name string) bool {
	for _, tool := range r.Tools {
		if tool == name {
			return true
		}
	}
	return false
}

func (r pilotRequest) outputs() []map[string]any {
	var out []map[string]any
	for _, item := range r.Input {
		if item["type"] == "function_call_output" {
			out = append(out, item)
		}
	}
	return out
}

type pilotTransport struct {
	m      *pilotMock
	target *url.URL
}

func (p pilotTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.String() != "https://api.openai.com/v1/responses" {
		p.m.other.Add(1)
		p.m.t.Errorf("model request addressed to %s %s", r.Method, r.URL)
		return nil, errors.New("refused by test transport")
	}
	clone := r.Clone(r.Context())
	clone.URL.Scheme, clone.URL.Host = p.target.Scheme, p.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

type pilotFixture struct {
	t       *testing.T
	s       *Server
	m       *Manager
	mock    *pilotMock
	token   string
	cred    *db.ChatGPTPlanCredential
	profile *db.ChatGPTPlanModelProfile
	backend sandbox.Backend
	// What a second panel process on the same database, data directory,
	// runner and mock endpoints needs (see restart).
	root, runnerURL, planRouteURL, oauthURL string
	cancel                                  context.CancelFunc
	shutdown                                context.CancelCauseFunc
	// config is the pilot configuration of the next boot. Nil: the test
	// limits, far above what a test suite sends in a day.
	config *PlanLivePilotConfig
	// keepCeiling: boot with the configuration as given, without raising
	// the database's stored daily limits to it.
	keepCeiling bool
}

// pilotTestLimits keeps the daily limits out of the way of tests that are
// not about them: every test in a suite shares one database and one UTC day.
func pilotTestLimits() *PlanLivePilotConfig {
	return &PlanLivePilotConfig{AccountDailyRequests: 10000, SystemDailyRequests: maxPlanDailyRequests, RaiseDailyLimits: true}
}

// boot starts a panel (manager already set) in live pilot mode on the
// fixture's database, data directory, runner and mock endpoints.
func (f *pilotFixture) boot() {
	t := f.t
	t.Helper()
	ctx, shutdown := context.WithCancelCause(context.Background())
	f.shutdown = shutdown
	f.cancel = func() { shutdown(context.Canceled) }
	cfg := f.config
	if cfg == nil {
		cfg = pilotTestLimits()
	}
	if !f.keepCeiling {
		// Tests share one database: each fixture sets the ceiling it needs
		// instead of inheriting the lowest an earlier test declared.
		raised := *cfg
		raised.RaiseDailyLimits = true
		cfg = &raised
	}
	f.s = New(ctx, f.m, t.TempDir(), f.root, t.TempDir(), WithSandbox(sandbox.NewClient(f.runnerURL, "phase19-runner-token"), sandbox.ModeRequired), WithPlanLivePilot(cfg))
	if f.s.planPilot == nil {
		t.Fatal("pilot mode did not come on")
	}
	f.s.applyPasswordVersion(1)
	f.s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example", Token: f.oauthURL + "/token"}, HTTP: &http.Client{Timeout: 10 * time.Second}}
	target, _ := url.Parse(f.planRouteURL)
	f.s.planPilotHTTP = &http.Client{Transport: pilotTransport{m: f.mock, target: target}}
	var err error
	if f.token, err = signJWTVersion(f.s.jwtKey, 1); err != nil {
		t.Fatal(err)
	}
}

// restart stops the panel and starts a new one on the same database and data
// directory: a new manager, engine, process identity and login session, with
// no provider, agents or approvals in memory. The runner, the sandbox backend
// and the mock endpoints keep running, as they would across a panel restart.
// It is the panel's orderly shutdown (cmd/artex: cancel with AbortShutdown,
// then drain), not a kill: the kill at each checkpoint of a tool call is the
// Phase 17E child-process harness, on the loopback provider.
func (f *pilotFixture) restart() {
	f.t.Helper()
	f.stop()
	f.start2()
}

// stop is the first half of restart: the panel's orderly shutdown.
func (f *pilotFixture) stop() {
	f.t.Helper()
	f.shutdown(agent.AbortShutdown)
	drain, done := context.WithTimeout(context.Background(), 30*time.Second)
	if err := f.s.Wait(drain); err != nil {
		f.t.Fatalf("the panel did not drain: %v", err)
	}
	done()
	f.s.archiveWG.Wait()
	<-f.s.side.done
	f.m.Close()
}

// start2 is the second half of restart: a new panel on the same database and
// data directory.
func (f *pilotFixture) start2() {
	f.t.Helper()
	m, err := NewManager(f.root, "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := m.SetWorkers(1); err != nil {
		f.t.Fatal(err)
	}
	f.m = m
	f.boot()
}

func (f *pilotFixture) do(method, path, body, bearer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, r)
	return w
}

func (f *pilotFixture) credential(owner, scopes, access string) (*db.ChatGPTPlanCredential, *db.ChatGPTPlanModelProfile) {
	t := f.t
	t.Helper()
	cred := &db.ChatGPTPlanCredential{OwnerSubject: owner, ClientID: "oaiapp_p19_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "p19-" + uuid.NewString(),
		Scopes: scopes, AccessToken: access, RefreshToken: "oauth-refresh-1", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := f.m.pg.SaveChatGPTPlanCredential(t.Context(), cred); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.m.pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID) })
	profile := &db.ChatGPTPlanModelProfile{Name: "p19-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "gpt-pilot-test"}
	if err := f.m.pg.SaveChatGPTPlanModelProfile(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	return cred, profile
}

const pilotScopes = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"

// newPilotFixture builds a panel in live pilot mode whose production provider
// reaches the mock through a transport. With podman it has a real runner and
// rootless Podman sandbox; without, a runner with no backend, which is enough
// for everything that ends before a tool runs.
// pilotFixturePreBoot, when set, changes a fixture before its first boot.
// Server tests of this package do not run in parallel.
var pilotFixturePreBoot func(*pilotFixture)

// pilotFixtureNoCapture builds the next fixture's sandbox without traffic
// capture, to show what a task and its operator are told when a request
// runs and nothing is captured.
var pilotFixtureNoCapture bool

// newPilotFixtureWith is a fixture without a sandbox whose configuration is
// set before its panel starts.
func newPilotFixtureWith(t *testing.T, setup func(*pilotFixture)) *pilotFixture {
	t.Helper()
	pilotFixturePreBoot = setup
	defer func() { pilotFixturePreBoot = nil }()
	return newPilotFixture(t, false, func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) })
}

func newPilotFixture(t *testing.T, podman bool, handler func(seq int, req pilotRequest, w http.ResponseWriter)) *pilotFixture {
	t.Helper()
	skipWithoutDSN(t)
	t.Setenv("ARTEX_DNS_RESOLVERS", "off")
	// A short path of its own, not t.TempDir(): the panel binds its capture
	// ingest socket under this directory, and a Unix socket path has room
	// for about a hundred characters. With the test's name in the path the
	// bind fails for a long name, and a panel without the ingest does not
	// enter live pilot mode.
	root, err := os.MkdirTemp("", "pf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	for _, dir := range []string{filepath.Join(root, "tasks"), filepath.Join(root, "egress-audit")} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(dir, 0o777)
	}
	m, err := NewManager(root, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var f *pilotFixture
	t.Cleanup(func() { f.m.Close() })
	t.Cleanup(func() { f.m.pg.SetBool(settingAgentTrafficBinding, false) })
	if err := m.SetWorkers(1); err != nil {
		t.Fatal(err)
	}
	f = &pilotFixture{t: t, m: m, mock: &pilotMock{t: t, handler: handler}, root: root}
	if pilotFixturePreBoot != nil {
		pilotFixturePreBoot(f)
	}
	if podman {
		f.backend = sandbox.NewDockerBackend(sandbox.DockerConfig{
			SocketPath: os.Getenv("ARTEX_SANDBOX_TEST_SOCKET"), WorkerImage: sandbox.DefaultWorkerImage,
			ProxyImage: "artex-egress-proxy:phase18d", WorkspaceRoot: filepath.Join(root, "tasks"), HostWorkspaceRoot: filepath.Join(root, "tasks"),
			AuditRoot: filepath.Join(root, "egress-audit"), HostAuditRoot: filepath.Join(root, "egress-audit"),
			TaskNetPrefix: "artex-p19-task-", EgressNet: "artex-p19-egress-net", CaptureEnabled: !pilotFixtureNoCapture,
		})
	}
	ledger, err := sandbox.OpenExecutionStore(filepath.Join(root, "runner-private", "executions.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	runner, err := sandbox.NewDurableRunnerServer("phase19-runner-token", "phase19", f.backend, ledger)
	if err != nil {
		t.Fatal(err)
	}
	runnerHTTP := httptest.NewServer(runner.Handler())
	t.Cleanup(runnerHTTP.Close)

	planRoute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := pilotRequest{Bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), Raw: string(raw)}
		var body struct {
			Tools []struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"tools"`
			Input []map[string]any `json:"input"`
		}
		_ = json.Unmarshal(raw, &body)
		_ = json.Unmarshal(raw, &req.Body)
		for _, ns := range body.Tools {
			for _, tool := range ns.Tools {
				req.Tools = append(req.Tools, tool.Name)
			}
		}
		req.Input = body.Input
		f.mock.mu.Lock()
		f.mock.requests = append(f.mock.requests, req)
		seq := len(f.mock.requests)
		f.mock.mu.Unlock()
		t.Logf("mock plan route: request %d tools=%v outputs=%d", seq, req.Tools, len(req.outputs()))
		w.Header().Set("X-Request-Id", fmt.Sprintf("req_p19_%d", seq))
		f.mock.handler(seq, req, w)
	}))
	t.Cleanup(planRoute.Close)
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Path != "/token" || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_id") != f.cred.ClientID || r.Form.Get("resource") != chatgptplan.Resource {
			t.Errorf("unexpected OAuth request %s %v", r.URL.Path, r.Form)
			http.Error(w, `{"error":"invalid_request"}`, 400)
			return
		}
		n := f.mock.refresh.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("oauth-access-%d", n+1), "refresh_token": fmt.Sprintf("oauth-refresh-%d", n+1), "token_type": "Bearer", "expires_in": 3600, "scope": pilotScopes})
	}))
	t.Cleanup(oauth.Close)

	oldSetupOut := setupTokenOut
	setupTokenOut = io.Discard
	t.Cleanup(func() { setupTokenOut = oldSetupOut })
	previousExecutor := agent.CurrentSandboxExecutor()
	previousResolve := agent.ToolResolve()
	t.Cleanup(func() {
		agent.SetSandboxExecutor(previousExecutor)
		agent.SetToolResolve(previousResolve)
		agent.SetWebFetchWithheld(nil)
	})
	f.runnerURL, f.planRouteURL, f.oauthURL = runnerHTTP.URL, planRoute.URL, oauth.URL
	f.boot()
	t.Cleanup(func() {
		stopTestServer(t, f.s, f.cancel)
		for _, task := range f.m.List() {
			if f.backend != nil {
				_ = f.backend.Delete(context.Background(), task.ID)
			}
			_, _ = f.m.DeleteTask(task.ID, DeleteTaskOptions{})
		}
	})
	f.cred, f.profile = f.credential("ARTEX", pilotScopes, "oauth-access-1")
	return f
}

type pilotTask struct {
	ID      int64  `json:"task_id"`
	RunID   string `json:"run_id"`
	AssetID int64  `json:"asset_id"`
	Confirm string `json:"start_confirmation"`
	Model   string `json:"model"`
	Budget  int    `json:"max_model_requests"`
	Started bool   `json:"started"`
}

func (f *pilotFixture) create(targetURL string) pilotTask {
	f.t.Helper()
	w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q}`, f.profile.ID, targetURL), f.token)
	var out pilotTask
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.ID == 0 {
		f.t.Fatalf("pilot create: %d %s", w.Code, w.Body.String())
	}
	if out.Started || out.Budget != 3 || out.Model != "gpt-pilot-test" || out.Confirm != fmt.Sprintf("send live model requests for task %d", out.ID) {
		f.t.Fatalf("pilot task: %+v", out)
	}
	return out
}

func (f *pilotFixture) start(p pilotTask) {
	f.t.Helper()
	w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token)
	if w.Code != 200 {
		f.t.Fatalf("pilot start: %d %s", w.Code, w.Body.String())
	}
}

// podmanPilot skips unless the rootless Podman environment is configured. The
// engine of a sandbox-required panel does not run a task without a working
// runner, so every test that lets the model be asked needs it.
func podmanPilot(t *testing.T) {
	t.Helper()
	if os.Getenv("ARTEX_PHASE16_E2E") != "1" {
		t.Skip("requires disposable PostgreSQL and rootless Podman")
	}
	t.Setenv("ARTEX_SANDBOX", sandbox.ModeRequired)
}

// dirs gives the rootless sandbox its per-task directories.
func (f *pilotFixture) dirs(p pilotTask) {
	f.t.Helper()
	id := strconv.FormatInt(p.ID, 10)
	for _, dir := range []string{filepath.Join(f.m.dir, "tasks", id), filepath.Join(f.m.dir, "egress-audit", id)} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			f.t.Fatal(err)
		}
		_ = os.Chmod(dir, 0o777)
	}
}

type pilotRecovery struct {
	Paused bool `json:"paused"`
	Held   bool `json:"held"`
	Blocks []struct {
		Classification string `json:"classification"`
		Reason         string `json:"reason"`
	} `json:"blocks"`
	ModelUsage      db.ChatGPTPlanModelUsage `json:"model_usage"`
	ResumeAvailable bool                     `json:"resume_available"`
}

func (f *pilotFixture) recovery(id int64) (pilotRecovery, string) {
	f.t.Helper()
	w := f.do("GET", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery", id), "", f.token)
	var view pilotRecovery
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil {
		f.t.Fatalf("recovery view: %d %s", w.Code, w.Body.String())
	}
	return view, w.Body.String()
}

// waitHeld waits until the task is held and returns the hold reasons.
func (f *pilotFixture) waitHeld(id int64) string {
	f.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		held, err := f.m.pg.ChatGPTPlanTaskHeld(f.t.Context(), id)
		if err == nil && held {
			var reasons []string
			rows, err := f.m.pg.QueryContext(f.t.Context(), `SELECT reason FROM chatgpt_plan_recovery_blocks WHERE task_id=$1 ORDER BY id`, id)
			if err != nil {
				f.t.Fatal(err)
			}
			for rows.Next() {
				var reason string
				_ = rows.Scan(&reason)
				reasons = append(reasons, reason)
			}
			rows.Close()
			return strings.Join(reasons, " | ")
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("task %d was not held: status=%s model requests=%d", id, f.m.TaskStatus(strconv.FormatInt(id, 10)), f.mock.count())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// settle gives a held task time to send a request it should not send.
func (f *pilotFixture) settle(want int) {
	f.t.Helper()
	time.Sleep(1500 * time.Millisecond)
	if got := f.mock.count(); got != want {
		f.t.Fatalf("%d model requests were sent, want %d", got, want)
	}
	if f.mock.other.Load() != 0 {
		f.t.Fatal("a model request was addressed outside the official endpoint")
	}
}

func pilotSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
	}
}

const pilotCompleted = `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":120,"output_tokens":30}}}`

func pilotCall(callID, name, args string) []string {
	return []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_x","summary":[]}}`,
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_x","summary":[],"encrypted_content":"ENC-%s"}}`, callID),
		fmt.Sprintf(`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":%q,"name":%q,"namespace":"artex","arguments":""}}`, callID, name),
		fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":1,"delta":%q}`, args),
		fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":1,"arguments":%q}`, args),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":%q,"name":%q,"namespace":"artex","arguments":%q}}`, callID, name, args),
		pilotCompleted,
	}
}

// Preparing the pilot sends nothing, whoever asks and whatever they ask for;
// and only the owner of a usable account can prepare it.
func TestPhase19PilotPreparationSendsNothingAndChecksTheAccount(t *testing.T) {
	f := newPilotFixture(t, false, func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) })
	_, theirs := f.credential("someone-else", pilotScopes, "oauth-access-other")
	_, noPlan := f.credential("ARTEX", "openid profile email offline_access resource.invoke", "oauth-access-noplan")
	_, noInvoke := f.credential("ARTEX", "openid profile email offline_access chatgpt.tokens.use.direct", "oauth-access-noinvoke")
	_, apiKey := f.credential("ARTEX", pilotScopes, "sk-proj-not-an-oauth-token")
	body := func(profile int64, target string, extra string) string {
		return fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q%s}`, profile, target, extra)
	}
	const target = "http://192.0.2.10:8080/proof"
	cases := []struct {
		name, body, bearer string
		code               int
	}{
		{"no session", body(f.profile.ID, target, ""), "", 401},
		{"no consent", fmt.Sprintf(`{"consent":false,"profile_id":%d,"target_url":%q}`, f.profile.ID, target), f.token, 400},
		{"no profile", fmt.Sprintf(`{"consent":true,"target_url":%q}`, target), f.token, 400},
		{"public target", body(f.profile.ID, "http://8.8.8.8/", ""), f.token, 400},
		{"https target", body(f.profile.ID, "https://192.0.2.10/", ""), f.token, 400},
		{"named target", body(f.profile.ID, "http://example.com/", ""), f.token, 400},
		{"openai as target", body(f.profile.ID, "https://api.openai.com/v1/responses", ""), f.token, 400},
		{"budget above five", body(f.profile.ID, target, `,"max_model_requests":6`), f.token, 400},
		{"negative budget", body(f.profile.ID, target, `,"max_model_requests":-1`), f.token, 400},
		{"endpoint override", body(f.profile.ID, target, `,"endpoint":"http://127.0.0.1:1/v1/responses"`), f.token, 400},
		{"model override", body(f.profile.ID, target, `,"model":"other"`), f.token, 400},
		{"api key field", body(f.profile.ID, target, `,"api_key":"sk-x"`), f.token, 400},
		{"another owner's profile", body(theirs.ID, target, ""), f.token, 403},
		{"unknown profile", body(987654321, target, ""), f.token, 403},
		{"account without plan scope", body(noPlan.ID, target, ""), f.token, 409},
		{"account without invoke scope", body(noInvoke.ID, target, ""), f.token, 409},
		{"account holding an API key", body(apiKey.ID, target, ""), f.token, 409},
	}
	var before int
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM tasks`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", c.body, c.bearer); w.Code != c.code {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
	}
	var after int
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM tasks`).Scan(&after); err != nil || after != before {
		t.Fatalf("a refused preparation created a task: %d -> %d (%v)", before, after, err)
	}
	p := f.create(target)
	// One pilot per process.
	if w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", body(f.profile.ID, target, ""), f.token); w.Code != 409 {
		t.Fatalf("second pilot: %d %s", w.Code, w.Body.String())
	}
	// The start needs the exact phrase, from the owner, for this task.
	startPath := fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID)
	for name, c := range map[string][2]string{
		"no body":           {``, f.token},
		"empty":             {`{}`, f.token},
		"true":              {`{"confirm":"true"}`, f.token},
		"yes":               {`{"confirm":"yes"}`, f.token},
		"other task":        {fmt.Sprintf(`{"confirm":"send live model requests for task %d"}`, p.ID+1), f.token},
		"case":              {fmt.Sprintf(`{"confirm":"Send live model requests for task %d"}`, p.ID), f.token},
		"unknown field":     {fmt.Sprintf(`{"confirm":%q,"force":true}`, p.Confirm), f.token},
		"no session":        {fmt.Sprintf(`{"confirm":%q}`, p.Confirm), ""},
		"not a login token": {fmt.Sprintf(`{"confirm":%q}`, p.Confirm), "not-a-session"},
	} {
		if w := f.do("POST", startPath, c[0], c[1]); w.Code == 200 {
			t.Errorf("start accepted with %s", name)
		}
	}
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID+1000), fmt.Sprintf(`{"confirm":"send live model requests for task %d"}`, p.ID+1000), f.token); w.Code == 200 {
		t.Fatal("start accepted for a task that is not the pilot")
	}
	// The validation routes do not exist in pilot mode.
	if w := f.do("POST", "/api/chatgpt-plan/validation/tasks", `{"consent":true,"target_ip":"192.0.2.10"}`, f.token); w.Code != 404 && w.Code != 405 {
		t.Fatalf("validation route in pilot mode: %d", w.Code)
	}
	f.settle(0)
	if f.mock.refresh.Load() != 0 {
		t.Fatal("preparing the pilot contacted the OAuth endpoint")
	}
	// The pilot adds nothing to what the task selector offers: the Plan
	// account and its model are in no provider list and no llm_profiles row.
	for _, path := range []string{"/api/llm", "/api/llm/profiles"} {
		w := f.do("GET", path, "", f.token)
		if w.Code != 200 || strings.Contains(w.Body.String(), "gpt-pilot-test") || strings.Contains(strings.ToLower(w.Body.String()), "chatgpt") {
			t.Fatalf("%s in pilot mode: %d %s", path, w.Code, w.Body.String())
		}
	}
	var selectable int
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM llm_profiles WHERE model='gpt-pilot-test'`).Scan(&selectable); err != nil || selectable != 0 {
		t.Fatalf("the pilot model is a selectable profile: %d %v", selectable, err)
	}
	// Another panel process in pilot mode did not prepare this task and does
	// not start it while the preparing process is running, even for its owner
	// with the right phrase. (After the preparer is gone it can: Phase 20B.)
	other := newPilotFixture(t, false, func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) })
	if w := other.do("POST", startPath, fmt.Sprintf(`{"confirm":%q}`, p.Confirm), other.token); w.Code != 409 {
		t.Fatalf("start in a panel process that did not prepare the task: %d %s", w.Code, w.Body.String())
	}
	other.settle(0)
	// Consent revoked before the start: the start is refused, nothing is sent.
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.do("POST", startPath, fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token); w.Code == 200 {
		t.Fatal("start accepted after consent was revoked")
	}
	f.settle(0)
}

// A usage limit ends the task's use of the model: one request, a hold that
// names the limit, no retry, no other provider, and no way to continue or to
// raise the budget from the recovery routes.
func TestPhase19PilotUsageLimitHoldsTheTask(t *testing.T) {
	podmanPilot(t)
	f := newPilotFixture(t, true, func(_ int, _ pilotRequest, w http.ResponseWriter) {
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"You have hit your limit. sk-should-never-appear"}}`)
	})
	p := f.create("http://192.0.2.10:8080/proof")
	f.dirs(p)
	f.settle(0)
	f.start(p)
	reason := f.waitHeld(p.ID)
	if !strings.Contains(reason, "subscription_sharing_usage_limit_exceeded") || !strings.Contains(reason, "quota_exhausted") || !strings.Contains(reason, "req_p19_1") || !strings.Contains(reason, "chatgpt.com/settings/usage") {
		t.Fatalf("hold reason: %q", reason)
	}
	if strings.Contains(reason, "hit your limit") || strings.Contains(reason, "sk-should-never-appear") {
		t.Fatalf("upstream body text reached the hold record: %q", reason)
	}
	f.settle(1)
	if got := f.mock.all()[0].Bearer; got != "oauth-access-1" {
		t.Fatalf("bearer %q", got)
	}
	view, raw := f.recovery(p.ID)
	if view.ModelUsage.Requests != 1 || view.ModelUsage.Limit != 3 || !view.ResumeAvailable {
		t.Fatalf("recovery view: %s", raw)
	}
	// Since Phase 20B the owner can resume a held live task, but only with
	// the confirmation phrase; retry and a larger budget stay refused. The
	// resume itself is exercised in the Phase 20B tests.
	for path, c := range map[string]struct {
		body string
		code int
	}{
		"resume": {`{"decision":"resume","justification":"try again"}`, 400},
		"retry":  {`{"decision":"retry","response_id":1,"tool_use_id":"x","justification":"try again","acknowledge_duplicate_effect":true,"consent":true,"review_digest":"x"}`, 409},
		"budget": {`{"consent":true,"add_requests":10,"justification":"more"}`, 409},
	} {
		if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/%s", p.ID, path), c.body, f.token); w.Code != c.code {
			t.Errorf("%s on a pilot task: %d %s, want %d", path, w.Code, w.Body.String(), c.code)
		}
	}
	f.settle(1)
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token); w.Code != 409 {
		t.Fatalf("second start: %d %s", w.Code, w.Body.String())
	}
	f.settle(1)
	if view, _ := f.recovery(p.ID); view.ModelUsage.Limit != 3 {
		t.Fatalf("budget changed: %+v", view.ModelUsage)
	}
}

// A 401 before the stream refreshes the OAuth token once, through the OAuth
// client of the account, and the request is sent again with the new token.
// The exchange counts once against the budget. A stream that then breaks
// holds the task.
func TestPhase19PilotRefreshesOnceThenHoldsOnABrokenStream(t *testing.T) {
	podmanPilot(t)
	f := newPilotFixture(t, true, func(_ int, req pilotRequest, w http.ResponseWriter) {
		if req.Bearer == "oauth-access-1" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"detail":"Unauthorized"}`)
			return
		}
		pilotSSE(w, pilotCall("call_1", "add_intent", `{"summary":"x"}`)[:4]...)
		w.(http.Flusher).Flush()
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			conn.Close()
		}
	})
	p := f.create("http://192.0.2.10:8080/proof")
	f.dirs(p)
	f.start(p)
	reason := f.waitHeld(p.ID)
	if !strings.Contains(reason, "incomplete") || !strings.Contains(reason, "interrupted_stream") {
		t.Fatalf("hold reason: %q", reason)
	}
	f.settle(2)
	reqs := f.mock.all()
	if reqs[0].Bearer != "oauth-access-1" || reqs[1].Bearer != "oauth-access-2" || f.mock.refresh.Load() != 1 {
		t.Fatalf("bearers %q %q refreshes=%d", reqs[0].Bearer, reqs[1].Bearer, f.mock.refresh.Load())
	}
	stored, err := f.m.pg.ChatGPTPlanCredential(t.Context(), f.cred.ID)
	if err != nil || stored.AccessToken != "oauth-access-2" || stored.RefreshToken != "oauth-refresh-2" || stored.Scopes != pilotScopes {
		t.Fatalf("stored credential after refresh: %+v %v", stored, err)
	}
	view, raw := f.recovery(p.ID)
	// Two HTTP requests reached the route, so two are counted: the one
	// answered 401 and the one sent after the refresh (Phase 20C review).
	if view.ModelUsage.Requests != 2 || view.ModelUsage.Failed != 2 {
		t.Fatalf("two requests were sent and %d counted (%d failed): %s", view.ModelUsage.Requests, view.ModelUsage.Failed, raw)
	}
	// The interrupted response asked for add_intent; no intent exists.
	task, _ := f.m.Task(strconv.FormatInt(p.ID, 10))
	if intents, err := task.Store.ListByKind(db.KindIntent, 10); err != nil || len(intents) != 0 {
		t.Fatalf("an interrupted response created an intent: %v %v", intents, err)
	}
}

// A refresh that no longer grants plan usage ends the task before a second
// request is sent.
func TestPhase19PilotStopsWhenThePlanGrantIsGone(t *testing.T) {
	podmanPilot(t)
	f := newPilotFixture(t, true, func(_ int, _ pilotRequest, w http.ResponseWriter) {
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`)
	})
	p := f.create("http://192.0.2.10:8080/proof")
	f.dirs(p)
	// Between preparation and start the stored grant loses the plan scope, as
	// a refresh after the owner withdrew plan usage would leave it.
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_credentials SET scopes='openid profile email offline_access resource.invoke' WHERE id=$1`, f.cred.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token); w.Code != 409 {
		t.Fatalf("start without the plan scope: %d %s", w.Code, w.Body.String())
	}
	f.settle(0)
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_credentials SET scopes=$2 WHERE id=$1`, f.cred.ID, pilotScopes); err != nil {
		t.Fatal(err)
	}
	f.start(p)
	reason := f.waitHeld(p.ID)
	if !strings.Contains(reason, "permission") || !strings.Contains(reason, "subscription_sharing_user_not_eligible") {
		t.Fatalf("hold reason: %q", reason)
	}
	f.settle(1)
}

// The whole pilot, with the real engine, runner and rootless Podman sandbox:
// three model requests through the production provider, one human approval,
// one request to the synthetic target, and a hold at the budget.
func TestPhase19PilotEndToEndPodman(t *testing.T) {
	podmanPilot(t)
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	var operations atomic.Int32
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		_, _ = io.WriteString(w, "PHASE19_SYNTHETIC_BODY")
	}))
	target.Listener = listener
	target.Start()
	defer target.Close()
	targetURL := target.URL + "/proof"

	var assetID atomic.Int64
	var unexpected atomic.Int32
	f := newPilotFixture(t, true, func(seq int, req pilotRequest, w http.ResponseWriter) {
		switch {
		case req.offers("add_intent") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall(fmt.Sprintf("call_intent_%d", seq), "add_intent", fmt.Sprintf(`{"summary":"Make one GET request to %s and state the body","asset_ids":[%d]}`, targetURL, assetID.Load()))...)
		case req.offers("add_intent"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The intent is open; waiting for the worker."}`, pilotCompleted)
		case req.offers("fixture_http_get") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall(fmt.Sprintf("call_get_%d", seq), "fixture_http_get", fmt.Sprintf(`{"url":%q}`, targetURL))...)
		case req.offers("fixture_http_get"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The body is PHASE19_SYNTHETIC_BODY."}`, pilotCompleted)
		default:
			unexpected.Add(1)
			http.Error(w, "unexpected", 500)
		}
	})
	p := f.create(targetURL)
	assetID.Store(p.AssetID)
	taskID := strconv.FormatInt(p.ID, 10)
	f.dirs(p)
	f.settle(0)
	if operations.Load() != 0 {
		t.Fatal("the target was reached before the pilot started")
	}
	f.start(p)
	approvalID := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	if operations.Load() != 0 {
		t.Fatal("the HTTP request ran before human approval")
	}
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approvalID, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	reason := f.waitHeld(p.ID)
	if !strings.Contains(reason, "model request budget (3 of 3)") {
		t.Fatalf("hold reason: %q", reason)
	}
	f.settle(3)
	if unexpected.Load() != 0 {
		t.Fatal("the mock saw a request it could not classify")
	}
	if operations.Load() != 1 {
		t.Fatalf("target operations=%d, want one", operations.Load())
	}
	reqs := f.mock.all()
	planner, worker, replayed := 0, 0, false
	for n, req := range reqs {
		if req.Bearer != "oauth-access-1" {
			t.Errorf("request %d bearer %q", n+1, req.Bearer)
		}
		if req.Body["store"] != false || req.Body["stream"] != true || req.Body["model"] != "gpt-pilot-test" {
			t.Errorf("request %d store/stream/model: %v %v %v", n+1, req.Body["store"], req.Body["stream"], req.Body["model"])
		}
		for _, field := range []string{"previous_response_id", "max_output_tokens", "temperature", "metadata", "truncation", "web_search", "WebFetch", "Bash", "shell", "report_finding", "prove_goal"} {
			if strings.Contains(req.Raw, `"`+field+`"`) {
				t.Errorf("request %d contains %q", n+1, field)
			}
		}
		// Offered: the planner's add_intent or the worker's GET, plus the
		// loop's scratch list. Nothing else, and never both agents' tools.
		for _, tool := range req.Tools {
			if tool != "add_intent" && tool != "fixture_http_get" && tool != "TodoWrite" {
				t.Errorf("request %d offered tool %q", n+1, tool)
			}
		}
		switch {
		case req.offers("add_intent") && !req.offers("fixture_http_get"):
			planner++
		case req.offers("fixture_http_get") && !req.offers("add_intent"):
			worker++
		default:
			t.Errorf("request %d offered tools %v", n+1, req.Tools)
		}
		// A request that follows a tool call carries the call, with its
		// namespace, and the call's result.
		for _, out := range req.outputs() {
			callID, _ := out["call_id"].(string)
			matched := false
			for i, item := range req.Input {
				if item["type"] == "function_call" && item["call_id"] == callID {
					matched = item["namespace"] == "artex" && item["arguments"] != "" && (item["name"] == "add_intent" || item["name"] == "fixture_http_get")
					// Its reasoning item comes back directly before it, through
					// the continuation journal, unchanged.
					if i == 0 || req.Input[i-1]["type"] != "reasoning" || req.Input[i-1]["encrypted_content"] != "ENC-"+callID {
						t.Errorf("request %d: call %s is not preceded by its reasoning item", n+1, callID)
					}
				}
			}
			result, _ := out["output"].(string)
			if !matched || result == "" {
				t.Errorf("request %d: result %s without its namespaced call, or empty: %v", n+1, callID, out)
			}
			replayed = true
		}
	}
	if planner < 1 || worker < 1 || planner+worker != 3 || !replayed {
		t.Fatalf("planner requests=%d worker requests=%d history replayed=%v", planner, worker, replayed)
	}
	view, raw := f.recovery(p.ID)
	if view.ModelUsage.Requests != 3 || view.ModelUsage.Limit != 3 || !view.ModelUsage.Exhausted || view.ResumeAvailable {
		t.Fatalf("recovery view: %s", raw)
	}
	// The approved call ran once in the sandbox, with a runner receipt, and
	// its result is stored for the conversation.
	var executionID string
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT execution_id FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, p.ID).Scan(&executionID); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT result::text FROM chatgpt_plan_tool_calls WHERE task_id=$1 AND tool_name='fixture_http_get' AND state='completed'`, p.ID).Scan(&stored); err != nil || !strings.Contains(stored, "PHASE19_SYNTHETIC_BODY") {
		t.Fatalf("stored tool result %q: %v", stored, err)
	}
	var status string
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT status FROM intercept_pending WHERE id=$1`, approvalID).Scan(&status); err != nil || status != "allowed" {
		t.Fatalf("approval status %q: %v", status, err)
	}
	rows, err := f.m.Traffic().Search(ip, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("captured exchanges=%v err=%v", rows, err)
	}
	// Nothing continues a pilot whose budget is used up: a resume needs the
	// phrase (400 without it) and is refused with it; the budget is not raised.
	for path, c := range map[string]struct {
		body string
		code int
	}{
		"resume":                 {`{"decision":"resume","justification":"continue"}`, 400},
		"resume with the phrase": {fmt.Sprintf(`{"decision":"resume","justification":"continue","confirm":%q}`, p.Confirm), 409},
		"budget":                 {`{"consent":true,"add_requests":3,"justification":"more"}`, 409},
	} {
		if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/%s", p.ID, strings.Fields(path)[0]), c.body, f.token); w.Code != c.code {
			t.Errorf("%s on the pilot task: %d %s, want %d", path, w.Code, w.Body.String(), c.code)
		}
	}
	f.settle(3)
	if operations.Load() != 1 {
		t.Fatalf("target operations=%d after the hold", operations.Load())
	}
	t.Logf("pilot task=%d run=%s execution=%s approval=%d model_requests=%d (planner %d, worker %d) target_operations=%d", p.ID, p.RunID, executionID, approvalID, len(reqs), planner, worker, operations.Load())
}

// With a budget that lets the worker read the tool result, the pilot ends by
// itself: the planner has no tool that declares a goal met, so when it answers
// without new work and the host's records show the approved GET delivered and
// its intent done, the task is finished instead of the model being asked again.
func TestPhase19PilotFinishesAfterTheResultPodman(t *testing.T) {
	podmanPilot(t)
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	var operations atomic.Int32
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		_, _ = io.WriteString(w, "PHASE19_SYNTHETIC_BODY")
	}))
	target.Listener = listener
	target.Start()
	defer target.Close()
	targetURL := target.URL + "/proof"

	var assetID atomic.Int64
	var intents, unexpected atomic.Int32
	f := newPilotFixture(t, true, func(seq int, req pilotRequest, w http.ResponseWriter) {
		switch {
		case req.offers("add_intent") && len(req.outputs()) == 0 && intents.CompareAndSwap(0, 1):
			pilotSSE(w, pilotCall(fmt.Sprintf("call_intent_%d", seq), "add_intent", fmt.Sprintf(`{"summary":"Make one GET request to %s and state the body","asset_ids":[%d]}`, targetURL, assetID.Load()))...)
		case req.offers("add_intent"):
			// After the intent exists the planner only ever answers in text:
			// first while the worker runs, then to say the goal is met.
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The goal is met. No further intents."}`, pilotCompleted)
		case req.offers("fixture_http_get") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall(fmt.Sprintf("call_get_%d", seq), "fixture_http_get", fmt.Sprintf(`{"url":%q}`, targetURL))...)
		case req.offers("fixture_http_get"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The body is PHASE19_SYNTHETIC_BODY."}`, pilotCompleted)
		default:
			unexpected.Add(1)
			http.Error(w, "unexpected", 500)
		}
	})
	w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q,"max_model_requests":5}`, f.profile.ID, targetURL), f.token)
	var p pilotTask
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.ID == 0 || p.Budget != 5 {
		t.Fatalf("pilot create with a budget of five: %d %s", w.Code, w.Body.String())
	}
	assetID.Store(p.AssetID)
	taskID := strconv.FormatInt(p.ID, 10)
	f.dirs(p)
	f.start(p)
	approvalID := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	if done, err := f.m.pg.ChatGPTPlanPilotGETDelivered(t.Context(), p.ID); err != nil || done {
		t.Fatalf("the GET counts as delivered before approval: %v %v", done, err)
	}
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approvalID, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for f.m.TaskStatus(taskID) != "done" {
		if held, _ := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); held {
			t.Fatalf("the pilot was held instead of finishing after %d model requests", f.mock.count())
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pilot did not finish: status=%s model requests=%d", f.m.TaskStatus(taskID), f.mock.count())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Planner two, worker two, planner one; the answer without work ended it.
	f.settle(5)
	if held, err := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); err != nil || held {
		t.Fatalf("a finished pilot is held: %v %v", held, err)
	}
	if unexpected.Load() != 0 {
		t.Fatal("the mock saw a request it could not classify")
	}
	if operations.Load() != 1 {
		t.Fatalf("target operations=%d, want one", operations.Load())
	}
	if done, err := f.m.pg.ChatGPTPlanPilotGETDelivered(t.Context(), p.ID); err != nil || !done {
		t.Fatalf("the GET is not recorded as delivered: %v %v", done, err)
	}
	// Done is the end of the workflow, not a proof: the goal stays open, no
	// finding exists, and the recorded reason says so.
	snap, err := task.Store.PlanningSnapshot(t.Context())
	if err != nil || snap.OpenGoals != 1 || snap.Ready != 0 || snap.Running != 0 || snap.Done != 1 {
		t.Fatalf("after the finish: %+v %v", snap, err)
	}
	var findings, said int
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM findings WHERE task_id=$1`, p.ID).Scan(&findings); err != nil || findings != 0 {
		t.Fatalf("findings after the finish: %d %v", findings, err)
	}
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM activity WHERE exploration_id=$1 AND worker='system' AND summary=$2`, task.Store.ID(), "Workflow completed; security goal remains unverified. "+planPilotFinishedReason).Scan(&said); err != nil || said != 1 {
		t.Fatalf("the workflow completion was recorded %d times: %v", said, err)
	}
	// Phase 20A: done, with the end reason that says it is not a verified
	// completion, and shown that way by the API.
	stored, err := f.m.pg.GetTask(p.ID)
	if err != nil || stored == nil || stored.Status != "done" || stored.EndReason != db.EndReasonWorkflowComplete {
		t.Fatalf("stored task: %+v %v", stored, err)
	}
	want := completionView{Status: "done", EndReason: db.EndReasonWorkflowComplete, Completion: CompletionWorkflowComplete, GoalsTotal: 1, GoalsMet: 0}
	if detail, listed := f.completionOf(taskID); detail != want || listed != want {
		t.Fatalf("detail %+v, list %+v, want %+v", detail, listed, want)
	}
	var claims int
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM activity WHERE exploration_id=$1 AND (lower(summary) LIKE '%goals met%' OR lower(summary) LIKE '%goals have been met%')`, task.Store.ID()).Scan(&claims); err != nil || claims != 0 {
		t.Fatalf("%d host activity lines claim met goals: %v", claims, err)
	}
}
