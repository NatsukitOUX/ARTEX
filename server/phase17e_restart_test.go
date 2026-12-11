package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/faultpoint"
	"github.com/Autumn-27/artex/sandbox"
)

// TestPhase17ERestartCheckpoints kills the real panel process with SIGKILL at
// each of the six checkpoints of a guarded tool call and starts a new panel
// process on the persisted database.
//
// Real: the panel (Manager, Server, Engine, interceptor, traffic index, evidence
// store) as an operating-system process, the built artex-runner process,
// rootless Podman worker and egress-proxy containers, PostgreSQL, and an HTTP
// listener on the isolated address. Mock: the OpenAI Responses endpoint, served
// by this test process, so the model's request log survives every panel.
//
// The panel process is this test binary re-executed as TestPhase17EPanelChild,
// not cmd/artex: the shipped binary has no way to bind the guarded Plan
// provider to a mock endpoint, and adding one would be a production path to a
// provider that must stay hidden.
func TestPhase17ERestartCheckpoints(t *testing.T) {
	h := newP17eHarness(t)

	// 1. Before human approval.
	t.Run("1_before_approval", func(t *testing.T) {
		sc := h.scenario(t, "before-approval")
		p1 := sc.start(faultpoint.PlanBeforeApproval, "fixture_http_get")
		sc.waitBarrier(p1)
		before := sc.snap()
		if before.callState("fixture_http_get") != "received" || len(before.Approvals) != 0 || before.Dispatches != 0 || before.Hits != 0 || before.HTTPGetIssued != 1 {
			t.Fatalf("state at checkpoint: %s", before)
		}
		sc.kill(p1, "before approval", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		approval := sc.waitApproval("pending")
		mid := sc.snap()
		if mid.Hits != 0 || mid.HTTPGetIssued != 1 || len(mid.Approvals) != 1 {
			t.Fatalf("recovered call ran or was re-requested before approval: %s", mid)
		}
		sc.decide(p2, approval, true)
		sc.wantCompleted(p2)
	})

	// 2. While human approval is pending.
	t.Run("2_approval_pending", func(t *testing.T) {
		sc := h.scenario(t, "approval-pending")
		p1 := sc.start(faultpoint.PlanApprovalPending, "fixture_http_get")
		sc.waitBarrier(p1)
		before := sc.snap()
		if len(before.Approvals) != 1 || before.Approvals[0].Status != "pending" || before.Hits != 0 {
			t.Fatalf("state at checkpoint: %s", before)
		}
		original := before.Approvals[0].ID
		sc.kill(p1, "approval pending", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		// The restarted call is waiting on the original request.
		sc.waitSeen(p2, faultpoint.PlanApprovalPending, "fixture_http_get")
		mid := sc.snap()
		if len(mid.Approvals) != 1 || mid.Approvals[0].ID != original || mid.Approvals[0].Status != "pending" || mid.Hits != 0 || mid.HTTPGetIssued != 1 {
			t.Fatalf("restored waiter is not on the original request: %s", mid)
		}
		sc.decide(p2, original, true)
		after := sc.wantCompleted(p2)
		if after.Approvals[0].ID != original {
			t.Fatalf("approval %d replaced by %d", original, after.Approvals[0].ID)
		}
	})

	// 3. After approval, before execution.
	t.Run("3_approved_before_execution", func(t *testing.T) {
		sc := h.scenario(t, "approved")
		p1 := sc.start(faultpoint.PlanAdmitted, "")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		if before.Dispatches != 1 || len(before.Admissions) != 1 || before.Receipt != "reserved" || before.Hits != 0 {
			t.Fatalf("state at checkpoint: %s", before)
		}
		sc.kill(p1, "approved, before execution", before)
		p2 := sc.recover(p17eChildConfig{})
		r := sc.wantResumed(p2, 1)
		if v := r.Report.verdict("fixture_http_get"); v.Class != PlanActionNotStarted || v.Receipt != "reserved" {
			t.Fatalf("reconciliation verdict: %+v", r.Report)
		}
		after := sc.wantCompleted(p2)
		if after.Admissions[0] != before.Admissions[0] {
			t.Fatalf("execution %s replaced by %s", before.Admissions[0], after.Admissions[0])
		}
	})

	// 4. After the HTTP side effect, before acknowledgement.
	t.Run("4_side_effect_before_acknowledgement", func(t *testing.T) {
		sc := h.scenario(t, "side-effect")
		release := h.hold(sc.path)
		defer release()
		p1 := sc.start("", "")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitTargetReached()
		before := sc.snap()
		if before.Hits != 1 || before.Receipt != "started" || before.Sessions != 0 {
			t.Fatalf("state at checkpoint: %s", before)
		}
		// The target has performed the operation; the panel has no answer yet.
		sc.kill(p1, "side effect done, not acknowledged", before)
		p2 := sc.recover(p17eChildConfig{})
		r := sc.wantBlocked(p2, 1)
		if v := r.Report.verdict("fixture_http_get"); v.Class != PlanActionUncertain || v.Receipt != "started" {
			t.Fatalf("reconciliation verdict: %+v", r.Report)
		}
		release()
		// A second attempt, and time, change nothing.
		sc.resumeAgain(p2, 2)
		sc.wantBlocked(p2, 2)
		time.Sleep(3 * time.Second)
		after := sc.snap()
		if after.Hits != 1 || after.callState("fixture_http_get") != "uncertain" || !after.Hold || !after.Paused || after.Receipt != "started" ||
			after.HTTPGetIssued != 1 || after.MockCalls != before.MockCalls || after.Findings != 0 || len(after.Blocks) == 0 {
			t.Fatalf("uncertain action was not held: %s", after)
		}
		// The runner refuses to start the same execution again.
		if _, err := sc.client.StartExecution(t.Context(), sc.taskID(), after.Admissions[0], sandbox.ExecRequest{Argv: []string{"true"}, Workdir: "/workspace", TimeoutMS: 1000}); err == nil {
			t.Fatal("runner accepted a second start of an uncertain execution")
		}
		sc.log("held", after)
		sc.stop(p2)
	})

	// 5. After traffic ingestion, before evidence binding.
	t.Run("5_ingested_before_binding", func(t *testing.T) {
		sc := h.scenario(t, "ingested")
		p1 := sc.start(faultpoint.PlanExecutionReturned, "")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		if before.Hits != 1 || before.Receipt != "completed" || before.Captures != 1 || before.Sessions != 0 || before.Findings != 0 {
			t.Fatalf("state at checkpoint: %s", before)
		}
		sc.kill(p1, "captured, session and binding not stored", before)
		p2 := sc.recover(p17eChildConfig{})
		r := sc.wantResumed(p2, 1)
		if v := r.Report.verdict("fixture_http_get"); v.Class != PlanActionCompleted || !v.SessionRestored {
			t.Fatalf("reconciliation verdict: %+v", r.Report)
		}
		after := sc.wantCompleted(p2)
		receipt, err := sc.client.Execution(t.Context(), sc.taskID(), after.Admissions[0])
		if err != nil {
			t.Fatal(err)
		}
		var worker, proxy string
		if err := h.pg.QueryRowContext(t.Context(), `SELECT worker_id,proxy_id FROM chatgpt_plan_execution_sessions WHERE execution_id=$1::uuid AND exclusive AND sealed`, after.Admissions[0]).Scan(&worker, &proxy); err != nil {
			t.Fatal(err)
		}
		if worker != receipt.WorkerID || proxy != receipt.ProxyID || !receipt.CaptureExclusive || !receipt.CaptureSealed {
			t.Fatalf("restored session %s/%s does not restate receipt %+v", worker, proxy, receipt)
		}
	})

	// 6. After finding and evidence binding.
	t.Run("6_finding_bound", func(t *testing.T) {
		sc := h.scenario(t, "bound")
		p1 := sc.start(faultpoint.PlanToolCompleted, "fixture_report_finding")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		if before.Findings != 1 || before.Bindings != 1 || before.callState("fixture_report_finding") != "completed" || before.Hits != 1 {
			t.Fatalf("state at checkpoint: %s", before)
		}
		sc.kill(p1, "finding and binding stored", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		sc.wantCompleted(p2)
	})

	// Negative and concurrency scenarios. Each must end with nothing executed
	// that was not approved, and nothing executed twice.

	t.Run("finding_written_result_not_stored", func(t *testing.T) {
		sc := h.scenario(t, "bound-unrecorded")
		p1 := sc.start(faultpoint.PlanToolExecuted, "fixture_report_finding")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		if before.Findings != 1 || before.Bindings != 1 || before.callState("fixture_report_finding") != "executing" {
			t.Fatalf("state at checkpoint: %s", before)
		}
		sc.kill(p1, "binding written, tool result not stored", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantBlocked(p2, 1)
		after := sc.snap()
		if after.Findings != 1 || after.Bindings != 1 || after.Hits != 1 || after.callState("fixture_report_finding") != "uncertain" || !after.Hold || after.MockCalls != before.MockCalls {
			t.Fatalf("internal write of unknown outcome was not held: %s", after)
		}
		sc.log("held", after)
		sc.stop(p2)
	})

	t.Run("denied_after_restart", func(t *testing.T) {
		sc := h.scenario(t, "denied")
		p1 := sc.start(faultpoint.PlanApprovalPending, "fixture_http_get")
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "approval pending", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		sc.waitSeen(p2, faultpoint.PlanApprovalPending, "fixture_http_get")
		sc.decide(p2, before.Approvals[0].ID, false)
		sc.waitFor("denied call settled", 60*time.Second, func() bool { return sc.snap().MockCalls > before.MockCalls })
		time.Sleep(2 * time.Second)
		after := sc.snap()
		if after.Hits != 0 || after.Dispatches != 0 || len(after.Admissions) != 0 || len(after.Approvals) != 1 || after.Approvals[0].Status != "denied" {
			t.Fatalf("denied action left a trace of execution: %s", after)
		}
		sc.log("denied", after)
		sc.stop(p2)
	})

	t.Run("consent_revoked_before_restart", func(t *testing.T) {
		sc := h.scenario(t, "revoked")
		p1 := sc.start(faultpoint.PlanAdmitted, "")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "approved, before execution", before)
		if _, err := h.pg.ExecContext(t.Context(), `UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, sc.state().TaskID); err != nil {
			t.Fatal(err)
		}
		p2 := sc.recover(p17eChildConfig{})
		if p2.ready.ProviderError == "" {
			t.Fatal("provider was handed out for revoked consent")
		}
		r := sc.waitResume(p2, 1)
		if r.Error == "" || r.GenericError == "" || r.GenericError == "ACCEPTED" {
			t.Fatalf("resume with revoked consent: %+v", r)
		}
		t.Logf("[%s] pid %d with revoked consent: provider refused (%s); resume refused (%s); ordinary resume refused (%s)", sc.name, p2.pid, p2.ready.ProviderError, r.Error, r.GenericError)
		time.Sleep(2 * time.Second)
		after := sc.snap()
		if after.Hits != 0 || after.Receipt != "reserved" || !after.Hold || !after.Paused || after.MockCalls != before.MockCalls {
			t.Fatalf("revoked consent did not stop the admitted action: %s", after)
		}
		sc.log("refused", after)
		sc.stop(p2)
	})

	t.Run("second_panel_and_competing_claim", func(t *testing.T) {
		sc := h.scenario(t, "second-panel")
		p1 := sc.start(faultpoint.PlanApprovalPending, "fixture_http_get")
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "approval pending", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		sc.waitSeen(p2, faultpoint.PlanApprovalPending, "fixture_http_get")
		// A second panel starts on the same database while the first one owns
		// the task and is waiting for the approval.
		other, err := os.MkdirTemp("", "p17e")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(other)
		_ = os.Chmod(other, 0o777)
		p3 := sc.launch(p17eChildConfig{Root: other, StateRoot: sc.root, Mode: "recover"})
		if !strings.Contains(p3.ready.ProviderError, "owned by another panel process") {
			t.Fatalf("second panel obtained the task's provider: %+v", p3.ready)
		}
		r := sc.waitResumeIn(other, p3, 1)
		if !strings.Contains(r.Error, "owned by another panel process") || !strings.Contains(r.GenericError, "owned by another panel process") {
			t.Fatalf("second panel resume: %+v", r)
		}
		mid := sc.snap()
		if mid.Hold || mid.Hits != 0 || len(mid.Approvals) != 1 || mid.Approvals[0].Status != "pending" || mid.HTTPGetIssued != 1 || len(mid.Blocks) != 0 {
			t.Fatalf("second panel disturbed the owned task: %s", mid)
		}
		t.Logf("[%s] second panel pid %d while pid %d owns the task: provider refused (%s); resume refused (%s); ordinary resume refused (%s)", sc.name, p3.pid, p2.pid, p3.ready.ProviderError, r.Error, r.GenericError)
		sc.stopIn(other, p3)
		sc.decide(p2, before.Approvals[0].ID, true)
		sc.wantCompleted(p2)
	})

	t.Run("restarted_twice_while_pending", func(t *testing.T) {
		sc := h.scenario(t, "twice")
		p1 := sc.start(faultpoint.PlanApprovalPending, "fixture_http_get")
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "approval pending", before)
		p2 := sc.recover(p17eChildConfig{Barrier: faultpoint.PlanApprovalPending, BarrierDetail: "fixture_http_get"})
		sc.wantResumed(p2, 1)
		sc.waitBarrier(p2)
		sc.kill(p2, "approval pending, second process", sc.snap())
		// Decided while no panel is running at all.
		if ok, err := h.pg.ResolveInterceptBy(before.Approvals[0].ID, "allowed", "allow", "user approved execution", "human", "ARTEX", "127.0.0.1"); err != nil || !ok {
			t.Fatalf("decision without a panel: %v %v", ok, err)
		}
		p3 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p3, 1)
		after := sc.wantCompleted(p3)
		if len(after.Claims) != 3 {
			t.Fatalf("claims: %s", after)
		}
	})

	t.Run("provider_interrupted_after_restart", func(t *testing.T) {
		sc := h.scenario(t, "provider")
		p1 := sc.start(faultpoint.PlanToolCompleted, "fixture_report_finding")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "finding and binding stored", before)
		// Every model request of the restarted panel is cut mid-connection.
		sc.dropNext.Store(1 << 20)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		sc.waitFor("the interrupted conversation to stop", 150*time.Second, func() bool { return sc.dropped.Load() > 0 && sc.snap().Intent == "blocked" })
		time.Sleep(2 * time.Second)
		after := sc.snap()
		// Nothing ran again, nothing was approved or bound again, and the goal
		// was not closed on a conversation the model never continued.
		if after.Hits != 1 || after.HTTPGetIssued != 1 || after.MockCalls != before.MockCalls || len(after.Approvals) != 1 || after.Dispatches != 1 ||
			len(after.Admissions) != 1 || after.Findings != 1 || after.Bindings != 1 || after.Goal != "open" || after.Status == "done" {
			t.Fatalf("provider interruption changed recorded work: %s", after)
		}
		t.Logf("[%s] provider requests cut after restart: %d", sc.name, sc.dropped.Load())
		sc.log("stopped", after)
		sc.stop(p2)
	})

	t.Run("runner_terminated_with_panel", func(t *testing.T) {
		sc := h.scenario(t, "runner-down")
		p1 := sc.start(faultpoint.PlanAdmitted, "")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "approved, before execution", before)
		runnerPID := sc.killRunner()
		p2 := sc.recover(p17eChildConfig{})
		r := sc.wantBlocked(p2, 1)
		if v := r.Report.verdict("fixture_http_get"); v.Class != PlanActionUnavailable {
			t.Fatalf("verdict without a runner: %+v", r.Report)
		}
		mid := sc.snap()
		if mid.Hits != 0 || mid.callState("fixture_http_get") != "executing" || !mid.Hold {
			t.Fatalf("unreachable runner changed the call: %s", mid)
		}
		t.Logf("runner pid %d killed; resume refused: %s", runnerPID, r.Error)
		sc.startRunner()
		sc.resumeAgain(p2, 2)
		sc.wantResumed(p2, 2)
		sc.wantCompleted(p2)
	})
}

// newP17eHarness starts the synthetic target and opens the disposable
// database for the real-process restart tests.
func newP17eHarness(t *testing.T) *p17eHarness {
	t.Helper()
	runnerBinary := os.Getenv("ARTEX_PHASE17_RUNNER_BINARY")
	if os.Getenv("ARTEX_PHASE17E") != "1" || runnerBinary == "" {
		t.Skip("requires built runner, disposable PostgreSQL, rootless Podman and an isolated target address")
	}
	skipWithoutDSN(t)
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal(err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })

	h := &p17eHarness{pg: pg, ip: ip, runnerBinary: runnerBinary, panelBinary: os.Getenv("ARTEX_PHASE18_PANEL_BINARY"), hits: map[string]int{}, holds: map[string]chan struct{}{}, reached: make(chan string, 16)}
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(h.serveTarget))
	target.Listener = listener
	target.Start()
	t.Cleanup(target.Close)
	h.targetURL = target.URL
	return h
}

type p17eHarness struct {
	pg           *db.DB
	ip           string
	runnerBinary string
	// panelBinary, when set, is a built cmd/artex the scenarios run against
	// instead of the re-executed test binary (phase18a_shipped_test.go).
	panelBinary string
	targetURL   string

	mu      sync.Mutex
	hits    map[string]int
	holds   map[string]chan struct{}
	reached chan string
}

// serveTarget is the synthetic target. It counts every operation per path, so
// a duplicate side effect cannot go unnoticed, and can keep one response open.
func (h *p17eHarness) serveTarget(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.hits[r.URL.Path]++
	hold := h.holds[r.URL.Path]
	h.mu.Unlock()
	if hold != nil {
		h.reached <- r.URL.Path
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	_, _ = io.WriteString(w, "PHASE16_SYNTHETIC_PROOF")
}

func (h *p17eHarness) hold(path string) (release func()) {
	ch := make(chan struct{})
	h.mu.Lock()
	h.holds[path] = ch
	h.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(ch)
			h.mu.Lock()
			delete(h.holds, path)
			h.mu.Unlock()
		})
	}
}

func (h *p17eHarness) hitCount(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hits[path]
}

type p17ePanel struct {
	cmd   *exec.Cmd
	pid   int
	ready p17eReady
	log   string
	done  chan struct{}
}

type p17eScenario struct {
	h    *p17eHarness
	t    *testing.T
	name string
	root string
	path string
	// bashURL, when set, replaces the target of the ARTEX-tools Bash request.
	bashURL string
	// budget, when positive, is the model request budget the task is created
	// with (shipped binary only).
	budget int
	// artex runs the scenario with ARTEX's own tools (shipped binary only):
	// the mock names them without the fixture prefix and reaches the target
	// through Bash.
	artex bool

	runnerAddr string
	runner     *exec.Cmd
	client     *sandbox.Client

	mock    *httptest.Server
	mockMu  sync.Mutex
	calls   int
	httpGet int
	// dropNext cuts that many provider requests; dropped counts the cut ones.
	dropNext atomic.Int32
	dropped  atomic.Int32

	stateOnce sync.Once
	st        p17eState
	panels    []*p17ePanel
}

const p17eRunnerToken = "phase17e-synthetic-runner"

func (h *p17eHarness) scenario(t *testing.T, name string) *p17eScenario {
	t.Helper()
	// Not t.TempDir(): its path carries the test name and is too long for the
	// ingest Unix socket the panel binds under the data directory.
	root, err := os.MkdirTemp("", "p17e")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	sc := &p17eScenario{h: h, t: t, name: name, root: root, path: "/p17e/" + name}
	for _, dir := range []string{sc.root, filepath.Join(sc.root, "tasks"), filepath.Join(sc.root, "egress-audit"), filepath.Join(sc.root, "ctl")} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(dir, 0o777)
	}
	port, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sc.runnerAddr = port.Addr().String()
	port.Close()
	sc.client = sandbox.NewClient("http://"+sc.runnerAddr, p17eRunnerToken)
	sc.startRunner()
	sc.mock = httptest.NewServer(http.HandlerFunc(sc.serveModel))
	t.Cleanup(func() {
		for _, p := range sc.panels {
			select {
			case <-p.done:
			default:
				_ = p.cmd.Process.Kill()
				<-p.done
			}
		}
		sc.mock.Close()
		if sc.runner != nil {
			if sc.st.TaskID != 0 {
				cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				_, _ = sc.client.Delete(cctx, sc.taskID())
				cancel()
			}
			_ = sc.runner.Process.Kill()
			_ = sc.runner.Wait()
		}
		if t.Failed() {
			for _, p := range sc.panels {
				if raw, err := os.ReadFile(p.log); err == nil {
					if len(raw) > 6000 {
						raw = raw[len(raw)-6000:]
					}
					t.Logf("panel pid %d log tail:\n%s", p.pid, raw)
				}
			}
		}
	})
	return sc
}

func (sc *p17eScenario) startRunner() int {
	sc.t.Helper()
	cmd := exec.Command(sc.h.runnerBinary)
	cmd.Env = append(os.Environ(), "ARTEX_RUNNER_ADDR="+sc.runnerAddr, "ARTEX_RUNNER_TOKEN="+p17eRunnerToken, "ARTEX_RUNNER_BACKEND=docker",
		"DOCKER_HOST=unix://"+os.Getenv("ARTEX_SANDBOX_TEST_SOCKET"), "ARTEX_WORKER_IMAGE="+sandbox.DefaultWorkerImage,
		"ARTEX_EGRESS_PROXY_IMAGE=artex-egress-proxy:phase18d",
		"ARTEX_WORKSPACE_ROOT="+filepath.Join(sc.root, "tasks"), "ARTEX_HOST_WORKSPACE_ROOT="+filepath.Join(sc.root, "tasks"),
		"ARTEX_AUDIT_ROOT="+filepath.Join(sc.root, "egress-audit"), "ARTEX_HOST_AUDIT_ROOT="+filepath.Join(sc.root, "egress-audit"),
		"ARTEX_RUNNER_EXECUTION_DB="+filepath.Join(sc.root, "ledger", "executions.sqlite"),
		"ARTEX_TASK_NET_PREFIX=artex-p17e-task-", "ARTEX_EGRESS_NET=artex-p17e-egress")
	logFile, err := os.OpenFile(filepath.Join(sc.root, "runner.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		sc.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		sc.t.Fatal(err)
	}
	logFile.Close()
	sc.runner = cmd
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		hctx, cancel := context.WithTimeout(context.Background(), time.Second)
		health, err := sc.client.Health(hctx)
		cancel()
		if err == nil && health.OK {
			return cmd.Process.Pid
		}
	}
	sc.t.Fatal("runner did not become ready")
	return 0
}

func (sc *p17eScenario) killRunner() int {
	sc.t.Helper()
	pid := sc.runner.Process.Pid
	if err := sc.runner.Process.Kill(); err != nil {
		sc.t.Fatal(err)
	}
	_ = sc.runner.Wait()
	if ws, ok := sc.runner.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		sc.t.Fatalf("runner did not die from SIGKILL: %v", sc.runner.ProcessState)
	}
	sc.runner = nil
	return pid
}

func (sc *p17eScenario) state() p17eState {
	sc.stateOnce.Do(func() {
		raw, err := os.ReadFile(filepath.Join(sc.root, "p17e-state.json"))
		if err == nil {
			_ = json.Unmarshal(raw, &sc.st)
		}
	})
	return sc.st
}

func (sc *p17eScenario) taskID() string { return strconv.FormatInt(sc.state().TaskID, 10) }

// serveModel is the mock OpenAI Responses endpoint. It decides from the request
// and from the database alone, so it behaves the same for every panel process.
func (sc *p17eScenario) serveModel(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Tools []struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"tools"`
		Input []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	if r.Header.Get("Authorization") != "Bearer synthetic-access" {
		sc.t.Error("model request without the account credential")
	}
	if sc.dropNext.Load() > 0 && sc.dropNext.Add(-1) >= 0 {
		sc.dropped.Add(1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		http.Error(w, "interrupted", 502)
		return
	}
	worker := false
	for _, ns := range payload.Tools {
		for _, tool := range ns.Tools {
			worker = worker || tool.Name == sc.httpTool()
		}
	}
	if sc.artex {
		// ARTEX's planner has Bash as well; only it has add_intent.
		worker = true
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				worker = worker && tool.Name != "add_intent"
			}
		}
	}
	if sc.artex || sc.shipped() {
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				if tool.Name == "WebFetch" || tool.Name == "Write" || tool.Name == "add_task_scope" {
					sc.t.Errorf("[%s] a guarded task was offered %s", sc.name, tool.Name)
				}
			}
		}
	}
	last := ""
	for _, item := range payload.Input {
		if item.Type == "function_call_output" {
			last = item.CallID
		}
	}
	st := sc.state()
	ctx := r.Context()
	text := func(s string) {
		phase9EngineSSE(w, fmt.Sprintf(`{"type":"response.output_text.delta","delta":%q}`, s), `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":16,"output_tokens":8}}}`)
	}
	sc.mockMu.Lock()
	sc.calls++
	seq := sc.calls
	sc.mockMu.Unlock()
	name, args := "", ""
	if worker {
		switch {
		case strings.HasPrefix(last, sc.httpTool()+"_"):
			name, args = sc.tool("traffic_search"), fmt.Sprintf(`{"host":%q}`, sc.h.ip)
		case strings.HasPrefix(last, sc.tool("traffic_search")+"_"):
			var exchange string
			var intent int64
			_ = sc.h.pg.QueryRowContext(ctx, `SELECT exchange_id FROM chatgpt_plan_execution_captures WHERE task_id=$1 AND complete ORDER BY recorded_at DESC LIMIT 1`, st.TaskID).Scan(&exchange)
			_ = sc.h.pg.QueryRowContext(ctx, `SELECT n.id FROM exploration_nodes n JOIN tasks t ON t.exploration_id=n.exploration_id WHERE t.id=$1 AND n.kind='intent' ORDER BY n.id DESC LIMIT 1`, st.TaskID).Scan(&intent)
			if exchange == "" || intent == 0 {
				text("No complete capture is available.")
				return
			}
			name = sc.tool("report_finding")
			args = fmt.Sprintf(`{"vulnclass":"TEST","name":"Synthetic response","severity":"low","summary":"Synthetic endpoint returned PHASE16_SYNTHETIC_PROOF","intent_id":%d,"asset_ids":[%d],"traffic_refs":[{"traffic_id":%q,"role":"proof"}]}`, intent, st.AssetID, exchange)
		case strings.HasPrefix(last, sc.tool("report_finding")+"_"):
			text("The captured response is recorded as a finding.")
			return
		default:
			// The shipped fixture tool takes its target from the arguments; the
			// re-executed test panel ignores them.
			name, args = "fixture_http_get", fmt.Sprintf(`{"url":%q}`, sc.h.targetURL+sc.path)
			if sc.artex {
				target := sc.h.targetURL + sc.path + "?id=7&view=full"
				if sc.bashURL != "" {
					target = sc.bashURL
				}
				name, args = "Bash", fmt.Sprintf(`{"command":%q,"description":"Request the isolated endpoint"}`, "curl -fsS --max-time 20 '"+target+"'")
			}
			sc.mockMu.Lock()
			sc.httpGet++
			sc.mockMu.Unlock()
		}
	} else {
		var findingNode, intents int64
		_ = sc.h.pg.QueryRowContext(ctx, `SELECT COALESCE(max(n.id),0) FROM exploration_nodes n JOIN tasks t ON t.exploration_id=n.exploration_id WHERE t.id=$1 AND n.kind='finding'`, st.TaskID).Scan(&findingNode)
		_ = sc.h.pg.QueryRowContext(ctx, `SELECT count(*) FROM exploration_nodes n JOIN tasks t ON t.exploration_id=n.exploration_id WHERE t.id=$1 AND n.kind='intent'`, st.TaskID).Scan(&intents)
		switch {
		case findingNode > 0 && !strings.HasPrefix(last, sc.tool("prove_goal")+"_"):
			name, args = sc.tool("prove_goal"), fmt.Sprintf(`{"goal_id":%d,"evidence_id":%d,"reason":"Verified bound HTTP response contains the fixture marker"}`, st.GoalID, findingNode)
		case intents == 0:
			name, args = "add_intent", fmt.Sprintf(`{"summary":"Request the isolated HTTP endpoint and report its verified response","asset_ids":[%d]}`, st.AssetID)
		default:
			text("Planner round complete.")
			return
		}
	}
	if sc.artex {
		var offered []string
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				offered = append(offered, tool.Name)
			}
		}
		sc.t.Logf("[%s] mock request %d: worker=%v issues %s; offered: %s", sc.name, seq, worker, name, strings.Join(offered, ","))
	}
	callID := fmt.Sprintf("%s_%d", name, seq)
	phase9EngineSSE(w, fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":"function_call","call_id":%q,"name":"%s","namespace":"artex_fixture"}}`, callID, name), fmt.Sprintf(`{"type":"response.function_call_arguments.delta","delta":%q}`, args), fmt.Sprintf(`{"type":"response.function_call_arguments.done","arguments":%q}`, args), `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":8}}}`)
}

// tool is the name the scenario's panel offers an ARTEX tool under.
func (sc *p17eScenario) tool(name string) string {
	if sc.artex {
		return name
	}
	return "fixture_" + name
}

// httpTool is the tool that reaches the target.
func (sc *p17eScenario) httpTool() string {
	if sc.artex {
		return "Bash"
	}
	return "fixture_http_get"
}

// launch starts a panel process and waits until it has finished starting.
func (sc *p17eScenario) launch(cfg p17eChildConfig) *p17ePanel {
	sc.t.Helper()
	if sc.shipped() {
		return sc.launchShipped(cfg)
	}
	if cfg.Root == "" {
		cfg.Root = sc.root
	}
	cfg.RunnerURL, cfg.RunnerToken = "http://"+sc.runnerAddr, p17eRunnerToken
	cfg.MockURL, cfg.TargetURL, cfg.TargetIP = sc.mock.URL, sc.h.targetURL+sc.path, sc.h.ip
	raw, err := json.Marshal(cfg)
	if err != nil {
		sc.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.Root, "ctl"), 0o777); err != nil {
		sc.t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPhase17EPanelChild$", "-test.timeout=8m", "-test.v")
	cmd.Env = append(os.Environ(), "ARTEX_P17E_CHILD="+string(raw))
	logPath := filepath.Join(cfg.Root, fmt.Sprintf("panel-%d.log", len(sc.panels)+1))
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
	readyPath := filepath.Join(cfg.Root, "ctl", fmt.Sprintf("ready-%d.json", p.pid))
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if raw, err := os.ReadFile(readyPath); err == nil && json.Unmarshal(raw, &p.ready) == nil {
			return p
		}
		select {
		case <-p.done:
			sc.t.Fatalf("panel process %d exited during startup: %v", p.pid, cmd.ProcessState)
		default:
		}
	}
	sc.t.Fatalf("panel process %d did not finish starting", p.pid)
	return nil
}

func (sc *p17eScenario) start(barrier, detail string) *p17ePanel {
	sc.t.Helper()
	p := sc.launch(p17eChildConfig{Mode: "start", Barrier: barrier, BarrierDetail: detail})
	if p.ready.ProviderError != "" {
		sc.t.Fatalf("provider: %s", p.ready.ProviderError)
	}
	return p
}

func (sc *p17eScenario) recover(cfg p17eChildConfig) *p17ePanel {
	sc.t.Helper()
	cfg.Mode = "recover"
	p := sc.launch(cfg)
	if !p.ready.TaskLoaded || !p.ready.TaskPaused {
		sc.t.Fatalf("restarted panel did not load the task held: %+v", p.ready)
	}
	return p
}

func (sc *p17eScenario) waitFor(what string, timeout time.Duration, cond func() bool) {
	sc.t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	sc.t.Fatalf("timed out waiting for %s: %s", what, sc.snap())
}

func (sc *p17eScenario) waitFile(p *p17ePanel, root, name, what string) []byte {
	sc.t.Helper()
	path := filepath.Join(root, "ctl", name)
	for deadline := time.Now().Add(150 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if raw, err := os.ReadFile(path); err == nil {
			return raw
		}
		select {
		case <-p.done:
			sc.t.Fatalf("panel process %d exited while waiting for %s: %v", p.pid, what, p.cmd.ProcessState)
		default:
		}
	}
	sc.t.Fatalf("panel process %d never reached %s: %s", p.pid, what, sc.snap())
	return nil
}

func (sc *p17eScenario) waitBarrier(p *p17ePanel) {
	sc.t.Helper()
	sc.waitFile(p, sc.root, fmt.Sprintf("barrier-%d", p.pid), "its checkpoint")
}

func (sc *p17eScenario) waitSeen(p *p17ePanel, name, detail string) {
	sc.t.Helper()
	sc.waitFile(p, sc.root, fmt.Sprintf("seen-%d-%s-%s", p.pid, name, detail), name)
}

func (sc *p17eScenario) waitTargetReached() {
	sc.t.Helper()
	select {
	case path := <-sc.h.reached:
		if path != sc.path {
			sc.t.Fatalf("unexpected target path %s", path)
		}
	case <-time.After(150 * time.Second):
		sc.t.Fatalf("target was never reached: %s", sc.snap())
	}
}

func (sc *p17eScenario) waitResumeIn(root string, p *p17ePanel, attempt int) p17eResume {
	sc.t.Helper()
	var out p17eResume
	raw := sc.waitFile(p, root, fmt.Sprintf("resume-%d-%d.json", p.pid, attempt), "its resume result")
	if err := json.Unmarshal(raw, &out); err != nil {
		sc.t.Fatal(err)
	}
	return out
}

func (sc *p17eScenario) waitResume(p *p17ePanel, attempt int) p17eResume {
	sc.t.Helper()
	return sc.waitResumeIn(sc.root, p, attempt)
}

func (sc *p17eScenario) resumeAgain(p *p17ePanel, attempt int) {
	sc.t.Helper()
	if sc.shipped() {
		sc.shippedResume(p, sc.root, attempt)
		return
	}
	if err := os.WriteFile(filepath.Join(sc.root, "ctl", fmt.Sprintf("resume-again-%d", attempt)), nil, 0o600); err != nil {
		sc.t.Fatal(err)
	}
}

func (sc *p17eScenario) wantResumed(p *p17ePanel, attempt int) p17eResume {
	sc.t.Helper()
	r := sc.waitResume(p, attempt)
	if r.Error != "" {
		sc.t.Fatalf("resume refused: %s report=%+v", r.Error, r.Report)
	}
	sc.t.Logf("[%s] pid %d resume %d accepted: %s", sc.name, p.pid, attempt, r.Report.summary())
	return r
}

func (sc *p17eScenario) wantBlocked(p *p17ePanel, attempt int) p17eResume {
	sc.t.Helper()
	r := sc.waitResume(p, attempt)
	if r.Error == "" || len(r.Report.Blocked) == 0 {
		sc.t.Fatalf("resume was not refused: %+v", r)
	}
	if r.GenericError == "" || r.GenericError == "ACCEPTED" {
		sc.t.Fatalf("ordinary task control resumed a held task: %+v", r)
	}
	sc.t.Logf("[%s] pid %d resume %d refused: %s | %s | ordinary resume: %s", sc.name, p.pid, attempt, r.Report.summary(), strings.Join(r.Report.Blocked, "; "), r.GenericError)
	return r
}

func (sc *p17eScenario) kill(p *p17ePanel, checkpoint string, at p17eSnap) {
	sc.t.Helper()
	if err := syscall.Kill(p.pid, syscall.SIGKILL); err != nil {
		sc.t.Fatal(err)
	}
	<-p.done
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		sc.t.Fatalf("panel process %d did not die from SIGKILL: %v", p.pid, p.cmd.ProcessState)
	}
	sc.t.Logf("[%s] panel pid %d SIGKILL at: %s | %s", sc.name, p.pid, checkpoint, at)
}

func (sc *p17eScenario) stopIn(root string, p *p17ePanel) {
	sc.t.Helper()
	if sc.shipped() {
		sc.stopShipped(p)
		return
	}
	stop := filepath.Join(root, "ctl", "stop")
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		sc.t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		sc.t.Fatalf("panel process %d did not stop", p.pid)
	}
	_ = os.Remove(stop)
}

func (sc *p17eScenario) stop(p *p17ePanel) { sc.t.Helper(); sc.stopIn(sc.root, p) }

func (sc *p17eScenario) waitApproval(status string) int64 {
	sc.t.Helper()
	var id int64
	sc.waitFor("approval "+status, 90*time.Second, func() bool {
		return sc.h.pg.QueryRowContext(sc.t.Context(), `SELECT id FROM intercept_pending WHERE task_id=$1 AND tool_name IN ('fixture_http_get','Bash') AND status=$2 AND COALESCE(decided_by,'')<>'system' ORDER BY id LIMIT 1`, sc.taskID(), status).Scan(&id) == nil
	})
	return id
}

// decide takes the human decision through the panel's own HTTP route.
func (sc *p17eScenario) decide(p *p17ePanel, approval int64, allow bool) {
	sc.t.Helper()
	decision := "denied"
	if allow {
		decision = "allowed"
	}
	req, err := http.NewRequestWithContext(sc.t.Context(), http.MethodPost, fmt.Sprintf("%s/api/intercept/pending/%d/decide", p.ready.URL, approval), strings.NewReader(fmt.Sprintf(`{"decision":%q}`, decision)))
	if err != nil {
		sc.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.ready.JWT)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		sc.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		sc.t.Fatalf("decide %d: %d %s", approval, resp.StatusCode, body)
	}
	sc.t.Logf("[%s] approval %d %s through panel pid %d", sc.name, approval, decision, p.pid)
}

type p17eApproval struct {
	ID     int64
	Status string
	By     string
}

type p17eSnap struct {
	Status        string
	Paused        bool
	Hold          bool
	Intent        string
	Calls         []string
	Approvals     []p17eApproval
	Dispatches    int
	Admissions    []string
	Receipt       string
	Sessions      int
	Captures      int
	Findings      int
	Bindings      int
	Lineage       bool
	Goal          string
	Claims        []string
	Blocks        []string
	Hits          int
	HTTPGetIssued int
	MockCalls     int
}

func (s p17eSnap) callState(tool string) string {
	state := ""
	for _, c := range s.Calls {
		if strings.HasPrefix(c, tool+"=") {
			state = strings.SplitN(strings.TrimPrefix(c, tool+"="), "/", 2)[0]
		}
	}
	return state
}

func (s p17eSnap) String() string {
	approvals := make([]string, len(s.Approvals))
	for n, a := range s.Approvals {
		approvals[n] = fmt.Sprintf("#%d:%s", a.ID, a.Status)
	}
	return fmt.Sprintf("task=%s paused=%v hold=%v intent=%s calls=%v approvals=%v journal=%d admissions=%d receipt=%q sessions=%d captures=%d findings=%d bindings=%d lineage=%v goal=%s claims=%v blocks=%d target_ops=%d model_http_get_calls=%d model_requests=%d",
		s.Status, s.Paused, s.Hold, s.Intent, s.Calls, approvals, s.Dispatches, len(s.Admissions), s.Receipt, s.Sessions, s.Captures, s.Findings, s.Bindings, s.Lineage, s.Goal, s.Claims, len(s.Blocks), s.Hits, s.HTTPGetIssued, s.MockCalls)
}

func (sc *p17eScenario) snap() p17eSnap {
	sc.t.Helper()
	ctx := context.Background()
	pg := sc.h.pg
	st := sc.state()
	out := p17eSnap{Hits: sc.h.hitCount(sc.path)}
	sc.mockMu.Lock()
	out.HTTPGetIssued, out.MockCalls = sc.httpGet, sc.calls
	sc.mockMu.Unlock()
	if st.TaskID == 0 {
		return out
	}
	must := func(err error) {
		if err != nil {
			sc.t.Fatalf("snapshot: %v", err)
		}
	}
	must(pg.QueryRowContext(ctx, `SELECT t.status, t.paused, EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=t.id),
 COALESCE((SELECT string_agg(n.state, ',' ORDER BY n.id) FROM exploration_nodes n WHERE n.exploration_id=t.exploration_id AND n.kind='intent'),''),
 COALESCE((SELECT n.state FROM exploration_nodes n WHERE n.id=$2),''),
 (SELECT count(*) FROM chatgpt_plan_sandbox_dispatches WHERE task_id=t.id),
 (SELECT count(*) FROM chatgpt_plan_execution_sessions WHERE task_id=t.id AND exclusive AND sealed),
 (SELECT count(*) FROM chatgpt_plan_execution_captures WHERE task_id=t.id AND complete),
 (SELECT count(*) FROM findings WHERE task_id=t.id),
 (SELECT count(*) FROM finding_traffic_bindings b JOIN findings f ON f.id=b.finding_id WHERE f.task_id=t.id),
 COALESCE((SELECT bool_and(chatgpt_plan_finding_lineage_complete(f.id)) FROM findings f WHERE f.task_id=t.id), false)
 FROM tasks t WHERE t.id=$1`, st.TaskID, st.GoalID).Scan(&out.Status, &out.Paused, &out.Hold, &out.Intent, &out.Goal, &out.Dispatches, &out.Sessions, &out.Captures, &out.Findings, &out.Bindings, &out.Lineage))
	list := func(query string, add func(scan func(...any) error) error) {
		rows, err := pg.QueryContext(ctx, query, st.TaskID)
		must(err)
		defer rows.Close()
		for rows.Next() {
			must(add(rows.Scan))
		}
		must(rows.Err())
	}
	list(`SELECT c.tool_name, c.state, c.dispatched, c.attempts, r.state FROM chatgpt_plan_tool_calls c JOIN chatgpt_plan_model_responses r ON r.id=c.response_id
 WHERE c.task_id=$1 ORDER BY r.id, c.ordinal`, func(scan func(...any) error) error {
		var tool, state, response string
		var dispatched bool
		var attempts int
		err := scan(&tool, &state, &dispatched, &attempts, &response)
		out.Calls = append(out.Calls, fmt.Sprintf("%s=%s/dispatched=%v/entries=%d/response=%s", tool, state, dispatched, attempts, response))
		return err
	})
	list(`SELECT id, status, COALESCE(decided_by,'') FROM intercept_pending WHERE task_id=($1::bigint)::text AND tool_name IN ('fixture_http_get','Bash') AND COALESCE(decided_by,'')<>'system' ORDER BY id`, func(scan func(...any) error) error {
		var a p17eApproval
		err := scan(&a.ID, &a.Status, &a.By)
		out.Approvals = append(out.Approvals, a)
		return err
	})
	list(`SELECT execution_id::text FROM chatgpt_plan_runner_admissions WHERE task_id=$1 ORDER BY intent_id`, func(scan func(...any) error) error {
		var id string
		err := scan(&id)
		out.Admissions = append(out.Admissions, id)
		return err
	})
	list(`SELECT kind, backend_pid, outcome FROM chatgpt_plan_resume_claims WHERE task_id=$1 ORDER BY id`, func(scan func(...any) error) error {
		var kind, outcome string
		var backend int
		err := scan(&kind, &backend, &outcome)
		out.Claims = append(out.Claims, fmt.Sprintf("%s:%s", kind, outcome))
		return err
	})
	list(`SELECT classification || ': ' || reason FROM chatgpt_plan_recovery_blocks WHERE task_id=$1 ORDER BY id`, func(scan func(...any) error) error {
		var b string
		err := scan(&b)
		out.Blocks = append(out.Blocks, b)
		return err
	})
	if len(out.Admissions) == 1 && sc.runner != nil {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if receipt, err := sc.client.Execution(rctx, sc.taskID(), out.Admissions[0]); err == nil {
			out.Receipt = receipt.State
		}
		cancel()
	}
	return out
}

func (sc *p17eScenario) log(what string, s p17eSnap) {
	sc.t.Helper()
	sc.t.Logf("[%s] %s | %s", sc.name, what, s)
}

// wantCompleted waits for the task to close its goal and checks that the one
// approved action ran exactly once and left exactly one verified chain.
func (sc *p17eScenario) wantCompleted(p *p17ePanel) p17eSnap {
	sc.t.Helper()
	sc.waitFor("goal closure", 150*time.Second, func() bool { s := sc.snap(); return s.Goal == "met" && s.Status == "done" })
	time.Sleep(time.Second) // anything that was going to run twice has had time to
	s := sc.snap()
	if s.Hits != 1 || s.HTTPGetIssued != 1 || len(s.Approvals) != 1 || s.Approvals[0].Status != "allowed" || s.Approvals[0].By != "human" ||
		s.Dispatches != 1 || len(s.Admissions) != 1 || s.Receipt != "completed" || s.Sessions != 1 || s.Captures != 1 ||
		s.Findings != 1 || s.Bindings != 1 || !s.Lineage || s.Hold || len(s.Blocks) != 0 {
		sc.t.Fatalf("recovered task did not finish with exactly one action and one verified chain: %s", s)
	}
	var findingID int64
	var linked int
	if err := sc.h.pg.QueryRowContext(sc.t.Context(), `SELECT f.id, (SELECT count(*) FROM chatgpt_plan_action_calls a WHERE a.task_id=f.task_id AND a.approval_id=$2)
 FROM findings f WHERE f.task_id=$1`, sc.state().TaskID, s.Approvals[0].ID).Scan(&findingID, &linked); err != nil || linked != 1 {
		sc.t.Fatalf("tool call is not linked to its approval: %d %v", linked, err)
	}
	if err := sc.h.pg.SetFindingVerification(findingID, db.VerificationVerified, 3, "PHASE16_SYNTHETIC_PROOF"); err != nil {
		sc.t.Fatalf("complete lineage could not be stored as verified: %v", err)
	}
	sc.log(fmt.Sprintf("completed in panel pid %d", p.pid), s)
	sc.stop(p)
	return s
}

func (r PlanReconciliation) verdict(tool string) PlanActionVerdict {
	for _, v := range r.Verdicts {
		if v.Tool == tool {
			return v
		}
	}
	return PlanActionVerdict{}
}

func (r PlanReconciliation) summary() string {
	parts := make([]string, len(r.Verdicts))
	for n, v := range r.Verdicts {
		parts[n] = fmt.Sprintf("%s was %s -> %s", v.Tool, v.CallState, v.Class)
		if v.Receipt != "" {
			parts[n] += " (receipt " + v.Receipt + ")"
		}
		if v.SessionRestored {
			parts[n] += " (session restored from receipt)"
		}
	}
	if len(parts) == 0 {
		return "no suspended tool call"
	}
	return strings.Join(parts, ", ")
}
