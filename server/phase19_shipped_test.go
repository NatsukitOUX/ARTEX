package server

import (
	"encoding/json"
	"fmt"
	"github.com/Autumn-27/artex/db"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The live pilot switch in the shipped cmd/artex. The binary is never given a
// ChatGPT credential here, and its outbound HTTPS is pointed at a closed local
// port, so nothing in this test can reach OpenAI whatever the binary does.

type p19Panel struct {
	t    *testing.T
	cmd  *exec.Cmd
	url  string
	log  string
	jwt  string
	done chan struct{}
}

func p19Start(t *testing.T, binary string, env ...string) *p19Panel {
	t.Helper()
	root := t.TempDir()
	keys := filepath.Join(root, "keys")
	for _, dir := range []string{filepath.Join(root, "skills"), keys} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(binary, "-addr", addr, "-data", root, "-proxy", "127.0.0.1:0", "-exec-uid", "-1")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"ARTEX_CONFIG="+filepath.Join(root, "absent.json"), "ARTEX_JWT_KEY_DIR="+keys, "ARTEX_SKILL_DIR="+filepath.Join(root, "skills"),
		"ARTEX_ALLOW_UNISOLATED=1", "ARTEX_RUNNER_URL=http://127.0.0.1:9", "ARTEX_RUNNER_TOKEN=phase19-unused",
		"HTTPS_PROXY=http://127.0.0.1:9", "https_proxy=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost")
	cmd.Env = append(cmd.Env, env...)
	p := &p19Panel{t: t, cmd: cmd, url: "http://" + addr, log: filepath.Join(root, "panel.log"), done: make(chan struct{})}
	logFile, err := os.Create(p.log)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	logFile.Close()
	go func() { _ = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

func (p *p19Panel) output() string {
	raw, _ := os.ReadFile(p.log)
	return string(raw)
}

// refusesToStart waits for the process to exit by itself, unsuccessfully.
func (p *p19Panel) refusesToStart(want string) {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(90 * time.Second):
		p.t.Fatalf("the panel kept running; log:\n%s", p.output())
	}
	if p.cmd.ProcessState.Success() || !strings.Contains(p.output(), want) {
		p.t.Fatalf("exit=%v, want a refusal naming %q; log:\n%s", p.cmd.ProcessState, want, p.output())
	}
}

func (p *p19Panel) login() {
	p.t.Helper()
	p.waitUp()
	var auth struct {
		Token string `json:"token"`
	}
	code, body := p.api("POST", "/api/auth/login", fmt.Sprintf(`{"username":"ARTEX","password":%q}`, p18aPassword))
	if code == 403 {
		m := p18aSetupToken.FindStringSubmatch(p.output())
		if m == nil {
			p.t.Fatal("the panel printed no setup token")
		}
		code, body = p.api("POST", "/api/auth/init", fmt.Sprintf(`{"password":%q,"setup_token":%q}`, p18aPassword, m[1]))
		forgetShippedPanelState(p.t)
	}
	if code != 200 || json.Unmarshal([]byte(body), &auth) != nil || auth.Token == "" {
		p.t.Fatalf("login: %d %s", code, body)
	}
	p.jwt = auth.Token
}

func (p *p19Panel) waitUp() {
	p.t.Helper()
	up := false
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline) && !up; time.Sleep(50 * time.Millisecond) {
		select {
		case <-p.done:
			p.t.Fatalf("the panel exited while starting; log:\n%s", p.output())
		default:
		}
		if resp, err := http.Get(p.url + "/api/health"); err == nil {
			up = resp.StatusCode == 200
			resp.Body.Close()
		}
	}
	if !up {
		p.t.Fatal("the panel did not start")
	}
}

func (p *p19Panel) api(method, path, body string) (int, string) {
	p.t.Helper()
	req, err := http.NewRequest(method, p.url+path, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	if p.jwt != "" {
		req.Header.Set("Authorization", "Bearer "+p.jwt)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestPhase19PilotSwitchShipped(t *testing.T) {
	binary := os.Getenv("ARTEX_PHASE18_PANEL_BINARY")
	if binary == "" {
		t.Skip("requires ARTEX_PHASE18_PANEL_BINARY (a built cmd/artex) and disposable PostgreSQL")
	}
	skipWithoutDSN(t)
	// A profile id no earlier test in this database can have created.
	const create = `{"consent":true,"profile_id":2000000001,"target_url":"http://192.0.2.10:8080/proof"}`

	// Anything but the exact acknowledgement, or an unsafe combination, stops
	// the start.
	p19Start(t, binary, "ARTEX_SANDBOX=required", "ARTEX_PLAN_LIVE_PILOT=1").refusesToStart("ARTEX_PLAN_LIVE_PILOT")
	p19Start(t, binary, "ARTEX_SANDBOX=required", "ARTEX_PLAN_LIVE_PILOT="+PlanLivePilotAck,
		"ARTEX_PLAN_VALIDATION="+PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL=http://127.0.0.1:9/v1/responses").refusesToStart("cannot be combined")
	p19Start(t, binary, "ARTEX_SANDBOX=off", "ARTEX_PLAN_LIVE_PILOT="+PlanLivePilotAck).refusesToStart("ARTEX_SANDBOX=required")

	// The default start has no pilot route.
	off := p19Start(t, binary, "ARTEX_SANDBOX=required")
	off.login()
	for _, path := range []string{"/api/chatgpt-plan/pilot/tasks", "/api/chatgpt-plan/pilot/tasks/1/start"} {
		if code, body := off.api("POST", path, create); code != 404 && code != 405 {
			t.Fatalf("%s without the switch: %d %s", path, code, body)
		}
	}
	if strings.Contains(off.output(), "PLAN LIVE PILOT MODE") {
		t.Fatal("the default start announced pilot mode")
	}

	// With the switch the routes exist, say so loudly in the log, need a
	// session, and prepare nothing without a connected account of the caller.
	on := p19Start(t, binary, "ARTEX_SANDBOX=required", "ARTEX_PLAN_LIVE_PILOT="+PlanLivePilotAck)
	on.waitUp()
	if code, body := on.api("POST", "/api/chatgpt-plan/pilot/tasks", create); code != 401 {
		t.Fatalf("pilot create without a session: %d %s", code, body)
	}
	on.login()
	if !strings.Contains(on.output(), "PLAN LIVE PILOT MODE IS ON") || !strings.Contains(on.output(), "https://api.openai.com/v1/responses") {
		t.Fatalf("pilot mode was not announced; log:\n%s", on.output())
	}
	if code, body := on.api("POST", "/api/chatgpt-plan/pilot/tasks", create); code != 403 {
		t.Fatalf("pilot create without a connected account: %d %s", code, body)
	}
	if code, body := on.api("POST", "/api/chatgpt-plan/pilot/tasks", `{"consent":true,"profile_id":1,"target_url":"http://192.0.2.10/","endpoint":"http://127.0.0.1:9/v1/responses"}`); code != 400 {
		t.Fatalf("pilot create with an endpoint field: %d %s", code, body)
	}
	if code, body := on.api("POST", "/api/chatgpt-plan/pilot/tasks/1/start", `{"confirm":"send live model requests for task 1"}`); code == 200 {
		t.Fatalf("pilot start without a prepared task: %d %s", code, body)
	}
	if code, body := on.api("POST", "/api/chatgpt-plan/validation/tasks", `{"consent":true,"target_ip":"192.0.2.10"}`); code != 404 && code != 405 {
		t.Fatalf("validation route in pilot mode: %d %s", code, body)
	}
	for _, path := range []string{"/api/llm", "/api/llm/profiles"} {
		if code, body := on.api("GET", path, ""); code != 200 || strings.Contains(strings.ToLower(body), "chatgpt") {
			t.Fatalf("%s in pilot mode: %d %s", path, code, body)
		}
	}
	if strings.Contains(on.output(), "STARTED") || strings.Contains(on.output(), "prepared for") {
		t.Fatalf("a pilot task was prepared or started; log:\n%s", on.output())
	}
}

// forgetShippedPanelState removes, when the test ends, what a shipped panel
// wrote for every task into the package's shared test database.
//
// The admin password of first-run setup: it is stored with password version 1,
// and every later fixture in the same process or database signs its session
// for version 0 (signJWT) and would be answered 401 "token is invalid or
// expired".
//
// The approval rule of the validation route's ARTEX-tools mode: it asks a
// human before every Bash call of every task, and a later test whose mock
// worker calls Bash would wait for a decision nobody gives.
func forgetShippedPanelState(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		pg, err := db.Open(os.Getenv("ARTEX_PG_DSN"))
		if err != nil {
			t.Errorf("the shipped panel's state was left in the test database: %v", err)
			return
		}
		defer pg.Close()
		if _, err := pg.Exec(`DELETE FROM settings WHERE key IN ($1,$2)`, authPassKey, authPwdVersionKey); err != nil {
			t.Errorf("the shipped panel's password was left in the test database: %v", err)
		}
		if _, err := pg.Exec(`DELETE FROM intercept_rules WHERE name=$1`, "plan validation HTTP approval (Bash)"); err != nil {
			t.Errorf("the shipped panel's Bash approval rule was left in the test database: %v", err)
		}
	})
}
