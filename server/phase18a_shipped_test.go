package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Shipped-binary mode of the restart harness.
//
// With ARTEX_PHASE18_PANEL_BINARY set to a built cmd/artex, the scenarios of
// TestPhase17ERestartCheckpoints and TestPhase17FOperatorRetry run against
// that executable instead of the re-executed test binary. The panel is started
// the way an operator starts it — flags and environment — in plan validation
// mode (server/chatgpt_plan_validation.go), and everything else goes through
// its HTTP API with a login session: first-run password setup, login, creating
// and starting the guarded task, approvals, operator resume and retry.
//
// What the harness still does outside the API is listed where it happens:
// it reads PostgreSQL for assertions, prepares the two task directories the
// rootless runner writes to, and reads the faultpoint marker files.

const p18aPassword = "phase18a-synthetic-operator-password"

var p18aSetupToken = regexp.MustCompile(`Setup token for the /setup page: ([0-9a-f]+)`)

func (sc *p17eScenario) shipped() bool { return sc.h.panelBinary != "" }

func (sc *p17eScenario) launchShipped(cfg p17eChildConfig) *p17ePanel {
	sc.t.Helper()
	root := cfg.Root
	if root == "" {
		root = sc.root
	}
	stateRoot := cfg.StateRoot
	if stateRoot == "" {
		stateRoot = root
	}
	// Keys (JWT signing key and secret.key) are shared by every panel of the
	// scenario, as they are by every panel of one deployment.
	keys := filepath.Join(sc.root, "keys")
	for _, dir := range []string{root, filepath.Join(root, "ctl"), filepath.Join(root, "skills"), keys} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			sc.t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		sc.t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(sc.h.panelBinary, "-addr", addr, "-data", root, "-proxy", "127.0.0.1:0", "-exec-uid", "-1")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"ARTEX_CONFIG="+filepath.Join(root, "absent.json"), "ARTEX_JWT_KEY_DIR="+keys, "ARTEX_SKILL_DIR="+filepath.Join(root, "skills"),
		// A plain user process cannot drop privileges; see PHASE18_VALIDATION.md.
		"ARTEX_ALLOW_UNISOLATED=1",
		"ARTEX_SANDBOX=required", "ARTEX_RUNNER_URL=http://"+sc.runnerAddr, "ARTEX_RUNNER_TOKEN="+p17eRunnerToken,
		"ARTEX_PLAN_VALIDATION="+PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL="+sc.mock.URL+"/v1/responses")
	if sc.artex {
		cmd.Env = append(cmd.Env, "ARTEX_PLAN_VALIDATION_TOOLS=artex")
	}
	if cfg.Barrier != "" {
		cmd.Env = append(cmd.Env, "ARTEX_PLAN_VALIDATION_FAULTPOINT="+cfg.Barrier+"|"+cfg.BarrierDetail)
	} else {
		cmd.Env = append(cmd.Env, "ARTEX_PLAN_VALIDATION_FAULTPOINT=observe")
	}
	logPath := filepath.Join(root, fmt.Sprintf("panel-%d.log", len(sc.panels)+1))
	logFile, err := os.Create(logPath)
	if err != nil {
		sc.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		sc.t.Fatal(err)
	}
	logFile.Close()
	p := &p17ePanel{cmd: cmd, pid: cmd.Process.Pid, log: logPath, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	sc.panels = append(sc.panels, p)
	p.ready = p17eReady{PID: p.pid, URL: "http://" + addr}

	exited := func(what string) {
		select {
		case <-p.done:
			sc.t.Fatalf("shipped panel %d exited while %s: %v", p.pid, what, cmd.ProcessState)
		default:
		}
	}
	// Up: the health route answers.
	up := false
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline) && !up; time.Sleep(50 * time.Millisecond) {
		exited("starting")
		if resp, err := http.Get(p.ready.URL + "/api/health"); err == nil {
			up = resp.StatusCode == 200
			resp.Body.Close()
		}
	}
	if !up {
		sc.t.Fatalf("shipped panel %d did not start", p.pid)
	}
	// Session: first-run setup with the token the panel printed, or a login.
	var auth struct {
		Token string `json:"token"`
	}
	code, body := sc.api(p, "POST", "/api/auth/login", fmt.Sprintf(`{"username":"ARTEX","password":%q}`, p18aPassword))
	if code == 403 {
		raw, _ := os.ReadFile(logPath)
		m := p18aSetupToken.FindSubmatch(raw)
		if m == nil {
			sc.t.Fatalf("shipped panel %d printed no setup token", p.pid)
		}
		code, body = sc.api(p, "POST", "/api/auth/init", fmt.Sprintf(`{"password":%q,"setup_token":%q}`, p18aPassword, m[1]))
		forgetShippedPanelState(sc.t)
	}
	if code != 200 || json.Unmarshal([]byte(body), &auth) != nil || auth.Token == "" {
		sc.t.Fatalf("shipped panel %d login: %d %s", p.pid, code, body)
	}
	p.ready.JWT = auth.Token

	statePath := filepath.Join(stateRoot, "p17e-state.json")
	if cfg.Mode == "start" {
		code, body := sc.api(p, "POST", "/api/chatgpt-plan/validation/tasks", fmt.Sprintf(`{"consent":true,"target_ip":%q,"max_model_requests":%d}`, sc.h.ip, sc.budget))
		var state p17eState
		if code != 201 || json.Unmarshal([]byte(body), &state) != nil || state.TaskID == 0 || state.RunID == "" {
			sc.t.Fatalf("create validation task: %d %s", code, body)
		}
		p17eWriteJSON(sc.t, statePath, state)
		// The rootless runner's containers write here under a mapped uid.
		id := strconv.FormatInt(state.TaskID, 10)
		for _, dir := range []string{filepath.Join(root, "tasks", id), filepath.Join(root, "egress-audit", id)} {
			if err := os.MkdirAll(dir, 0o777); err != nil {
				sc.t.Fatal(err)
			}
			_ = os.Chmod(dir, 0o777)
		}
		if code, body := sc.api(p, "POST", "/api/chatgpt-plan/validation/tasks/"+id+"/start", ""); code != 200 {
			sc.t.Fatalf("start validation task: %d %s", code, body)
		}
		p.ready.TaskLoaded = true
		return p
	}
	// Recovery: the task as the restarted panel shows it to its owner.
	if code, body := sc.api(p, "GET", sc.recoveryPath(""), ""); code == 200 {
		var view planRecoveryView
		if err := json.Unmarshal([]byte(body), &view); err != nil {
			sc.t.Fatal(err)
		}
		p.ready.TaskLoaded, p.ready.TaskPaused = true, view.Paused
	} else {
		sc.t.Fatalf("recovery view of shipped panel %d: %d %s", p.pid, code, body)
	}
	if !cfg.NoResume {
		r := sc.shippedResume(p, root, 1)
		// The shipped panel binds the guarded provider when the operator asks
		// it to resume, not at start; a refused binding is reported there.
		if r.Error != "" && len(r.Report.Verdicts) == 0 && len(r.Report.Blocked) == 0 {
			p.ready.ProviderError = r.Error
		}
	}
	return p
}

// shippedResume takes the operator's resume decision through the recovery
// route and records the outcome where the scenarios read it. A refused resume
// is followed by an ordinary task-control resume, which must be refused too.
func (sc *p17eScenario) shippedResume(p *p17ePanel, root string, attempt int) p17eResume {
	sc.t.Helper()
	out := p17eResume{PID: p.pid, Attempt: attempt}
	code, body := sc.api(p, "POST", sc.recoveryPath("/resume"), fmt.Sprintf(`{"decision":"resume","justification":"harness resume %d"}`, attempt))
	var answer struct {
		Detail string             `json:"detail"`
		Report PlanReconciliation `json:"report"`
	}
	_ = json.Unmarshal([]byte(body), &answer)
	out.Report = answer.Report
	if code != 200 {
		out.Error = answer.Detail
		if out.Error == "" {
			out.Error = fmt.Sprintf("HTTP %d %s", code, strings.TrimSpace(body))
		}
		gcode, gbody := sc.api(p, "POST", "/api/tasks/"+sc.taskID()+"/control", `{"action":"resume"}`)
		if gcode/100 == 2 {
			out.GenericError = "ACCEPTED"
		} else {
			var gerr struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal([]byte(gbody), &gerr)
			out.GenericError = gerr.Error
			if out.GenericError == "" {
				out.GenericError = fmt.Sprintf("HTTP %d", gcode)
			}
		}
	}
	p17eWriteJSON(sc.t, filepath.Join(root, "ctl", fmt.Sprintf("resume-%d-%d.json", p.pid, attempt)), out)
	return out
}

// stopShipped ends the panel the way an operator does: SIGTERM.
func (sc *p17eScenario) stopShipped(p *p17ePanel) {
	sc.t.Helper()
	if err := syscall.Kill(p.pid, syscall.SIGTERM); err != nil {
		sc.t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(60 * time.Second):
		sc.t.Fatalf("shipped panel %d did not stop on SIGTERM", p.pid)
	}
}

// addScope adds an address to the task's scope through the panel.
func (sc *p17eScenario) addScope(p *p17ePanel, ip string) {
	sc.t.Helper()
	if sc.shipped() {
		if code, body := sc.api(p, "POST", "/api/tasks/"+sc.taskID()+"/scope", fmt.Sprintf(`{"kind":"ip","value":%q,"reason":"phase17f changed scope"}`, ip)); code/100 != 2 {
			sc.t.Fatalf("add scope: %d %s", code, body)
		}
		return
	}
	if err := os.WriteFile(filepath.Join(sc.root, "ctl", "add-scope"), []byte(ip), 0o600); err != nil {
		sc.t.Fatal(err)
	}
	sc.waitFile(p, sc.root, "add-scope-done", "the scope change")
}
