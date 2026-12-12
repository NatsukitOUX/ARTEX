package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
)

// The kill harness. A second process, started from this test binary, runs a
// panel in live pilot mode with the production provider on the mock transport
// and kills itself (SIGKILL, no shutdown path) at a named checkpoint of the
// GET's tool call. The parent keeps the runner, the sandbox and the mock
// route, as they would survive a panel crash, then starts a panel on the same
// database and data directory and checks what an operator finds.
//
// The child is not a second test: it is skipped unless the harness started it.

const p20cChildEnv = "ARTEX_P20C_KILL_CHILD"

type p20cChildSpec struct {
	Root, RunnerURL, PlanRouteURL, OAuthURL, TargetURL, Faultpoint string
	ProfileID                                                      int64
	// ApproveGET: the child allows the GET's approval request, as the
	// operator would, before the checkpoint.
	ApproveGET bool
	// Occurrence: die at the nth time the checkpoint is reached (0 or 1:
	// the first).
	Occurrence int
	// ResumeTask and ResumeConfirm: instead of preparing and starting a
	// task, send the owner's resume decision for this one.
	ResumeTask    int64
	ResumeConfirm string
	// AccountDailyLimit, when set, is the daily account limit this panel is
	// started with, without raising the database's stored limits.
	AccountDailyLimit int
}

type p20cChildTask struct {
	Task    pilotTask `json:"task"`
	Reached string    `json:"reached"`
}

func TestPhase20CKillChild(t *testing.T) {
	raw := os.Getenv(p20cChildEnv)
	if raw == "" {
		t.Skip("started only by the kill harness")
	}
	var spec p20cChildSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_DNS_RESOLVERS", "off")
	m, err := NewManager(spec.Root, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetWorkers(1); err != nil {
		t.Fatal(err)
	}
	f := &pilotFixture{t: t, m: m, mock: &pilotMock{t: t}, root: spec.Root, runnerURL: spec.RunnerURL, planRouteURL: spec.PlanRouteURL, oauthURL: spec.OAuthURL,
		profile: &db.ChatGPTPlanModelProfile{ID: spec.ProfileID}}
	if spec.AccountDailyLimit > 0 {
		f.config = &PlanLivePilotConfig{AccountDailyRequests: spec.AccountDailyLimit, SystemDailyRequests: maxPlanDailyRequests}
		f.keepCeiling = true
	}
	f.boot()
	note := filepath.Join(spec.Root, "p20c-child.json")
	var task pilotTask
	write := func(reached string) {
		b, _ := json.Marshal(p20cChildTask{Task: task, Reached: reached})
		tmp := note + ".tmp"
		_ = os.WriteFile(tmp, b, 0o600)
		_ = os.Rename(tmp, note)
	}
	if spec.ResumeTask > 0 {
		task = pilotTask{ID: spec.ResumeTask, Confirm: spec.ResumeConfirm}
	} else {
		w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q,"max_model_requests":5}`, spec.ProfileID, spec.TargetURL), f.token)
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &task) != nil || task.ID == 0 {
			t.Fatalf("child: pilot create: %d %s", w.Code, w.Body.String())
		}
	}
	taskID := strconv.FormatInt(task.ID, 10)
	write("")
	var hits atomic.Int32
	faultpoint.Set(func(name, detail string) {
		if name != spec.Faultpoint || (detail != planPilotHTTPTool && detail != taskID) {
			return
		}
		if n := int(hits.Add(1)); n != max(spec.Occurrence, 1) {
			return
		}
		write(name)
		// No deferred call, no shutdown handler, no flushed buffer.
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	})
	if spec.ResumeTask > 0 {
		body, _ := json.Marshal(map[string]string{"decision": "resume", "justification": "continue the supervised pilot after the restart", "confirm": task.Confirm})
		w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/resume", task.ID), string(body), f.token)
		t.Fatalf("child: the resume returned (%d %s) without reaching %s", w.Code, w.Body.String(), spec.Faultpoint)
	}
	f.dirs(task)
	f.start(task)
	if spec.ApproveGET {
		approval := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
		live, _ := f.m.Task(taskID)
		if err := live.interceptor.Decide(approval, true, "ARTEX", "127.0.0.1"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(90 * time.Second)
	t.Fatalf("child: checkpoint %s was not reached", spec.Faultpoint)
}

// killPanelAt runs the child to its checkpoint and returns the task it left.
func (sc *pilot20b) killPanelAt(point string, approve bool) pilotTask {
	sc.f.t.Helper()
	return sc.killPanel(p20cChildSpec{Faultpoint: point, ApproveGET: approve}, nil)
}

// killPanel stops the parent's panel, runs a child panel on the same
// database, data directory, runner and mock, and returns once the child is
// dead from SIGKILL: by its own hand at spec.Faultpoint, or by the parent's
// when kill is closed (for a point only the mock can see, such as the middle
// of a response). The parent's panel is started again before it returns.
func (sc *pilot20b) killPanel(spec p20cChildSpec, kill <-chan struct{}) pilotTask {
	f := sc.f
	t := f.t
	t.Helper()
	// The parent's own panel goes away first: one panel per data directory.
	f.stop()
	spec.Root, spec.RunnerURL, spec.PlanRouteURL, spec.OAuthURL, spec.TargetURL, spec.ProfileID = f.root, f.runnerURL, f.planRouteURL, f.oauthURL, sc.targetURL, f.profile.ID
	note := filepath.Join(f.root, "p20c-child.json")
	_ = os.Remove(note)
	raw, _ := json.Marshal(spec)
	cmd := exec.Command(os.Args[0], "-test.run=^TestPhase20CKillChild$", "-test.count=1", "-test.timeout=150s")
	// ARTEX_P17E_CHILD tells the package's TestMain that this process is a
	// panel started by a harness: it uses the database its parent selected
	// and does not wait for the package lock the parent holds.
	cmd.Env = append(os.Environ(), p20cChildEnv+"="+string(raw), "ARTEX_P17E_CHILD=1")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	var err error
	external := false
	select {
	case err = <-exited:
	case <-kill:
		external = true
		_ = cmd.Process.Signal(syscall.SIGKILL)
		err = <-exited
	case <-time.After(140 * time.Second):
		_ = cmd.Process.Signal(syscall.SIGKILL)
		<-exited
		t.Fatalf("the child reached neither %q nor the parent's kill point\n%s", spec.Faultpoint, tailOf(out.String()))
	}
	var exit *exec.ExitError
	killed := errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signaled() && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
	var left p20cChildTask
	if data, rerr := os.ReadFile(note); rerr == nil {
		_ = json.Unmarshal(data, &left)
	}
	if !killed || left.Task.ID == 0 || (!external && left.Reached != spec.Faultpoint) {
		t.Fatalf("the child was not killed as planned (point=%q external=%v err=%v reached=%q task=%d)\n%s", spec.Faultpoint, external, err, left.Reached, left.Task.ID, tailOf(out.String()))
	}
	if spec.ResumeTask == 0 {
		sc.assetID.Store(left.Task.AssetID)
	}
	f.start2()
	return left.Task
}

func tailOf(s string) string {
	if len(s) > 6000 {
		return s[len(s)-6000:]
	}
	return s
}

// A panel killed at each checkpoint of the GET's tool call leaves a task that
// the next panel holds, that sends and runs nothing until the owner decides,
// and whose GET reaches the target at most once whatever happens next.
func TestPhase20CKilledPanelRecoversPodman(t *testing.T) {
	cases := []struct {
		point   string
		approve bool
		// ranBefore: target requests seen when the panel died.
		ranBefore int32
	}{
		{faultpoint.PlanApprovalPending, false, 0},
		{faultpoint.PlanAdmitted, true, 0},
		{faultpoint.PlanExecutionReturned, true, 1},
		{faultpoint.PlanToolCompleted, true, 1},
	}
	for _, c := range cases {
		t.Run(c.point, func(t *testing.T) {
			sc := newPilot20b(t)
			f := sc.f
			p := sc.killPanelAt(c.point, c.approve)
			taskID := strconv.FormatInt(p.ID, 10)
			requests := f.mock.count()
			// What the next panel finds, before anyone decides anything.
			f.settle(requests)
			before := sc.counts(p)
			t.Logf("after the kill at %s: %+v, model requests=%d, target operations=%d", c.point, before, requests, sc.operations.Load())
			if sc.operations.Load() != c.ranBefore {
				t.Fatalf("target operations %d, want %d", sc.operations.Load(), c.ranBefore)
			}
			if held, err := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); err != nil || !held {
				t.Fatalf("the task is not held: %v %v", held, err)
			}
			if detail, _ := f.completionOf(taskID); detail.Completion != CompletionHeld {
				t.Fatalf("shown as %+v", detail)
			}
			if !c.approve && before.Pending != 1 {
				t.Fatalf("the approval request did not survive the kill: %+v", before)
			}
			view, raw := f.recovery(p.ID)
			t.Logf("recovery view: %.1500s", raw)
			if code, body := sc.resume(p, ""); code != 400 {
				t.Fatalf("resume without the phrase: %d %s", code, body)
			}
			f.settle(requests)
			code, body := sc.resume(p, p.Confirm)
			t.Logf("resume (offered=%v): %d %.600s", view.ResumeAvailable, code, body)
			if code == 200 {
				if !c.approve {
					if sc.operations.Load() != 0 {
						t.Fatal("the GET ran without an approval")
					}
					sc.approveGET(p)
				}
				deadline := time.Now().Add(90 * time.Second)
				for f.m.TaskStatus(taskID) != "done" {
					if held, _ := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); held || time.Now().After(deadline) {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
			} else if code != 409 {
				t.Fatalf("resume: %d %s", code, body)
			}
			time.Sleep(1500 * time.Millisecond)
			final := sc.counts(p)
			held, _ := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID)
			stored, err := f.m.pg.GetTask(p.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("final: status=%s end_reason=%q held=%v %+v model requests=%d target operations=%d", stored.Status, stored.EndReason, held, final, f.mock.count(), sc.operations.Load())
			// The invariants of every case.
			if sc.operations.Load() > 1 || final.Dispatches > 1 || final.Admissions > 1 || final.GETCalls != 1 {
				t.Fatalf("the GET was repeated: %+v operations=%d", final, sc.operations.Load())
			}
			if n := f.mock.count(); n > 5 {
				t.Fatalf("%d model requests on a budget of 5", n)
			}
			if stored.Status != "done" && !held {
				t.Fatalf("the task is neither finished nor held: %s", stored.Status)
			}
			if stored.Status == "done" && (stored.EndReason != db.EndReasonWorkflowComplete || sc.operations.Load() != 1 || final.GETCompleted != 1) {
				t.Fatalf("finished without one delivered GET: %+v %+v operations=%d", stored, final, sc.operations.Load())
			}
			if sc.unexpected.Load() != 0 {
				t.Fatal("the mock saw a request it could not classify")
			}
			var asks int
			if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM intercept_pending WHERE task_id=$1 AND COALESCE(decided_by,'') NOT IN ('system','rule','model')`, taskID).Scan(&asks); err != nil || asks > 1 {
				t.Fatalf("%d approval requests were put to a person (%v)", asks, err)
			}
			// What each checkpoint must come to.
			switch c.point {
			case faultpoint.PlanApprovalPending, faultpoint.PlanToolCompleted:
				if stored.Status != "done" || f.mock.count() != 5 {
					t.Fatalf("status=%s model requests=%d; want done in 5", stored.Status, f.mock.count())
				}
			case faultpoint.PlanAdmitted:
				// Admitted and never executed: the runner's receipt says so,
				// and the resumed call runs it once.
				if stored.Status != "done" || f.mock.count() != 5 {
					t.Fatalf("status=%s model requests=%d; want done in 5", stored.Status, f.mock.count())
				}
			case faultpoint.PlanExecutionReturned:
				// The GET reached the target and its output died with the
				// panel. It is not sent again; the model is told it ran and
				// that the output is gone. The workflow was therefore not
				// delivered, and the task must not be reported complete.
				if sc.operations.Load() != 1 || stored.Status == "done" || !held {
					t.Fatalf("status=%s held=%v target operations=%d; want held with the one GET that ran before the kill", stored.Status, held, sc.operations.Load())
				}
				var isError bool
				if err := f.m.pg.QueryRowContext(t.Context(), `SELECT COALESCE(result_is_error,false) FROM chatgpt_plan_tool_calls WHERE task_id=$1 AND tool_name='fixture_http_get'`, p.ID).Scan(&isError); err != nil || !isError {
					t.Fatalf("the lost output was recorded as a result (%v %v)", isError, err)
				}
			}
			if strings.Contains(raw, "oauth-access") || strings.Contains(raw, "oauth-refresh") {
				t.Fatal("the recovery view contains a token")
			}
		})
	}
}

// p20cUsage is what the usage accounting of one task says.
type p20cUsage struct {
	Rows       []ledgerRow
	Requests   int // counted against the task's budget
	Unfinished int // reserved and never closed: counted, outcome unknown
	HTTP       int // requests the mock route actually received
}

func (sc *pilot20b) usageOf(p pilotTask) p20cUsage {
	f := sc.f
	f.t.Helper()
	u := p20cUsage{Rows: f.ledger(p.ID), HTTP: f.mock.count()}
	usage, err := f.m.pg.ChatGPTPlanModelUsageOf(f.t.Context(), p.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	u.Requests, u.Unfinished = usage.Requests, usage.Unfinished
	return u
}

// finish drives a resumed task to its end: it approves the GET if it is
// asked for, and returns when the task is done or held again.
func (sc *pilot20b) finish(p pilotTask) {
	f := sc.f
	f.t.Helper()
	taskID := strconv.FormatInt(p.ID, 10)
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if f.m.TaskStatus(taskID) == "done" {
			return
		}
		if held, _ := f.m.pg.ChatGPTPlanTaskHeld(f.t.Context(), p.ID); held {
			return
		}
		var pending int64
		_ = f.m.pg.QueryRowContext(f.t.Context(), `SELECT COALESCE(max(id),0) FROM intercept_pending WHERE task_id=$1 AND status='pending' AND tool_name='fixture_http_get'`, taskID).Scan(&pending)
		if pending > 0 {
			if live, ok := f.m.Task(taskID); ok {
				_ = live.interceptor.Decide(pending, true, "ARTEX", "127.0.0.1")
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, raw := f.recovery(p.ID)
	f.t.Fatalf("task %d neither finished nor was held again: %s", p.ID, raw)
}

// The four crash cases the Phase 20C review left open, with the production
// provider on the mock transport: a panel killed (SIGKILL) while a model
// response is streaming, between the reservation of a request and its
// transmission, during the operator's resume, and inside the 401
// refresh-and-resend. After each: the accounting never undercounts, the
// stored limits still bind, a human approval is neither lost nor invented,
// nothing continues before the owner's decision, and the GET reaches the
// target at most once.
func TestPhase20CKilledMidRequestOrResumePodman(t *testing.T) {
	type outcome struct {
		p             pilotTask
		before, after p20cUsage
		countsBefore  pilot20bCounts
		done, held    bool
		endReason     string
	}
	// run applies the checks common to every case and returns what happened.
	// kill leaves the panel dead and restarted; approvalsByHuman is how many
	// approval requests a person answered before the kill.
	run := func(t *testing.T, sc *pilot20b, p pilotTask, opsBefore int32, wantResumeRefused string) outcome {
		t.Helper()
		f := sc.f
		taskID := strconv.FormatInt(p.ID, 10)
		o := outcome{p: p}
		// What the next panel finds. Nothing moves until the owner decides.
		time.Sleep(1500 * time.Millisecond)
		o.before, o.countsBefore = sc.usageOf(p), sc.counts(p)
		t.Logf("after the kill: usage=%+v counts=%+v target operations=%d", o.before, o.countsBefore, sc.operations.Load())
		if held, err := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); err != nil || !held {
			t.Fatalf("the task is not held after the kill: %v %v", held, err)
		}
		if detail, _ := f.completionOf(taskID); detail.Completion != CompletionHeld {
			t.Fatalf("shown as %+v", detail)
		}
		if sc.operations.Load() != opsBefore {
			t.Fatalf("target operations %d after the kill, want %d", sc.operations.Load(), opsBefore)
		}
		// Conservative accounting: every request the route received is
		// counted, in the ledger and against the budget.
		if o.before.HTTP > len(o.before.Rows) || o.before.Requests != len(o.before.Rows) {
			t.Fatalf("undercounted: %+v", o.before)
		}
		f.settle(o.before.HTTP)
		if again := sc.usageOf(p); again.Requests != o.before.Requests {
			t.Fatalf("usage moved while the task was held: %+v -> %+v", o.before, again)
		}
		// The stored limits are the ones in force, whatever died.
		if u, raw := f.usage(); u.Limits.Task != 5 || u.Retries != 0 {
			t.Fatalf("limits after the kill: %s", raw)
		}
		if code, body := sc.resume(p, ""); code != 400 {
			t.Fatalf("resume without the phrase: %d %s", code, body)
		}
		code, body := sc.resume(p, p.Confirm)
		t.Logf("resume: %d %.500s", code, body)
		if wantResumeRefused != "" {
			if code != 409 || !strings.Contains(body, wantResumeRefused) {
				t.Fatalf("resume: %d %s; want a refusal naming %q", code, body, wantResumeRefused)
			}
			f.settle(o.before.HTTP)
		} else {
			if code != 200 {
				t.Fatalf("resume: %d %s", code, body)
			}
			sc.finish(p)
		}
		time.Sleep(1500 * time.Millisecond)
		o.after = sc.usageOf(p)
		final := sc.counts(p)
		stored, err := f.m.pg.GetTask(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		o.held, _ = f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID)
		o.done, o.endReason = stored.Status == "done", stored.EndReason
		_, raw := f.recovery(p.ID)
		i := strings.Index(raw, `"recovery_blocks"`)
		t.Logf("final: status=%s end_reason=%q held=%v usage=%+v counts=%+v target operations=%d %.400s", stored.Status, stored.EndReason, o.held, o.after, final, sc.operations.Load(), raw[max(i, 0):])
		// Invariants of every case.
		if o.after.Requests > 5 || len(o.after.Rows) > 5 || o.after.HTTP > 5 {
			t.Fatalf("more than the budget of 5: %+v", o.after)
		}
		if o.after.HTTP > len(o.after.Rows) || o.after.Requests != len(o.after.Rows) {
			t.Fatalf("undercounted: %+v", o.after)
		}
		for n, r := range o.after.Rows {
			if r.Route != "live" {
				t.Fatalf("ledger row %d is not a live request: %+v", n, r)
			}
		}
		if sc.operations.Load() > 1 || final.Dispatches > 1 || final.Admissions > 1 || final.GETCalls > 1 {
			t.Fatalf("the GET was repeated: %+v target operations=%d", final, sc.operations.Load())
		}
		if !o.done && !o.held {
			t.Fatalf("the task is neither finished nor held: %s", stored.Status)
		}
		if o.done && (o.endReason != db.EndReasonWorkflowComplete || sc.operations.Load() != 1 || final.GETCompleted != 1) {
			t.Fatalf("reported complete without one delivered GET: %+v %+v", stored, final)
		}
		// Approvals: no request to a person is decided by anything but a
		// person, and the GET is put to a person at most once.
		var asks, strays int
		if err := f.m.pg.QueryRowContext(t.Context(), `SELECT
 count(*) FILTER (WHERE COALESCE(decided_by,'') NOT IN ('system','rule','model')),
 count(*) FILTER (WHERE status='allowed' AND COALESCE(decided_by,'')='' )
 FROM intercept_pending WHERE task_id=$1 AND tool_name='fixture_http_get'`, taskID).Scan(&asks, &strays); err != nil || asks > 1 || strays != 0 {
			t.Fatalf("%d approval requests for the GET were put to a person, %d allowed by nobody (%v)", asks, strays, err)
		}
		if sc.operations.Load() == 1 && final.Allowed == 0 {
			t.Fatal("the GET ran without an allowed approval")
		}
		if sc.unexpected.Load() != 0 {
			t.Fatal("the mock saw a request it could not classify")
		}
		if strings.Contains(raw, "oauth-access") || strings.Contains(raw, "oauth-refresh") {
			t.Fatal("the recovery view contains a token")
		}
		return o
	}
	// cutStream makes the mock send the beginning of request seq's response
	// and then hold the connection; cut is closed once that much is out.
	cutStream := func(sc *pilot20b, seq int, events []string) chan struct{} {
		cut := make(chan struct{})
		var once sync.Once
		sc.failWith = func(n int, w http.ResponseWriter) bool {
			if n != seq {
				return false
			}
			pilotSSE(w, events...)
			w.(http.Flusher).Flush()
			once.Do(func() { close(cut) })
			time.Sleep(20 * time.Second) // the panel is dead long before this
			return true
		}
		return cut
	}
	unauthorizedAt := func(sc *pilot20b, seq int) {
		sc.failWith = func(n int, w http.ResponseWriter) bool {
			if n != seq {
				return false
			}
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"detail":"Unauthorized"}`))
			return true
		}
	}

	t.Run("response streaming: the GET call half received", func(t *testing.T) {
		sc := newPilot20b(t)
		// Request 3 is the worker's first: the stream names the GET call and
		// is cut before it completes.
		cut := cutStream(sc, 3, pilotCall("call_get_cut", "fixture_http_get", fmt.Sprintf(`{"url":%q}`, sc.targetURL))[:4])
		p := sc.killPanel(p20cChildSpec{}, cut)
		o := run(t, sc, p, 0, "")
		// The cut request stays counted with no outcome; the half-received
		// call was never stored, asked about or run.
		if o.before.HTTP != 3 || len(o.before.Rows) != 3 || o.before.Rows[2].State != "sent" || o.before.Unfinished != 1 {
			t.Fatalf("after the kill: %+v", o.before)
		}
		if o.countsBefore.Approvals != o.countsBefore.Allowed || o.countsBefore.GETCalls != 0 || o.countsBefore.Admissions != 0 {
			t.Fatalf("a half-received tool call left records: %+v", o.countsBefore)
		}
		// The task asks again (request 4), runs the GET once on approval,
		// reports (request 5) and stops at its budget: the cut request cost
		// the one the planner would have closed with.
		if o.done || !o.held || o.after.Requests != 5 || sc.operations.Load() != 1 || o.after.Rows[2].State != "sent" {
			t.Fatalf("done=%v held=%v usage=%+v target operations=%d", o.done, o.held, o.after, sc.operations.Load())
		}
	})

	t.Run("response streaming: after the GET ran", func(t *testing.T) {
		sc := newPilot20b(t)
		// Request 4 is the worker's report after the GET; it is cut midway.
		cut := cutStream(sc, 4, []string{`{"type":"response.output_text.delta","delta":"The body is PHASE20B_"}`})
		p := sc.killPanel(p20cChildSpec{ApproveGET: true}, cut)
		o := run(t, sc, p, 1, "")
		if o.before.HTTP != 4 || o.before.Rows[3].State != "sent" || o.countsBefore.GETCompleted != 1 {
			t.Fatalf("after the kill: %+v %+v", o.before, o.countsBefore)
		}
		// The GET is not sent again; its stored result is what the worker
		// reports from in request 5. No request is left for the planner.
		if o.done || !o.held || o.after.Requests != 5 || sc.operations.Load() != 1 {
			t.Fatalf("done=%v held=%v usage=%+v target operations=%d", o.done, o.held, o.after, sc.operations.Load())
		}
	})

	t.Run("reserved, not transmitted", func(t *testing.T) {
		sc := newPilot20b(t)
		p := sc.killPanel(p20cChildSpec{Faultpoint: faultpoint.PlanModelReserved, Occurrence: 3}, nil)
		o := run(t, sc, p, 0, "")
		// Two requests reached the route and three are counted: the third
		// was reserved and the panel died before sending it.
		if o.before.HTTP != 2 || len(o.before.Rows) != 3 || o.before.Rows[2].State != "sent" || o.before.Requests != 3 {
			t.Fatalf("after the kill: %+v", o.before)
		}
		if o.done || !o.held || o.after.Requests != 5 || o.after.HTTP != 4 || sc.operations.Load() != 1 {
			t.Fatalf("done=%v held=%v usage=%+v target operations=%d", o.done, o.held, o.after, sc.operations.Load())
		}
	})

	t.Run("reserved, not transmitted, at the stored daily limit", func(t *testing.T) {
		sc := newPilot20b(t)
		f := sc.f
		// The database's ceiling: 3 per account per day. The panel that
		// dies is started with 5000 and without the raise.
		f.config = &PlanLivePilotConfig{AccountDailyRequests: 3, SystemDailyRequests: maxPlanDailyRequests}
		f.restart()
		p := sc.killPanel(p20cChildSpec{Faultpoint: faultpoint.PlanModelReserved, Occurrence: 3, AccountDailyLimit: 5000}, nil)
		if got, err := f.m.pg.ChatGPTPlanEffectiveLimits(t.Context(), db.ChatGPTPlanRequestLimits{AccountPerDay: 5000}); err != nil || got.AccountPerDay != 3 {
			t.Fatalf("the stored limit after the kill: %+v %v", got, err)
		}
		// The request that was never sent used the day's last unit. The
		// resume is refused: the uncertain request is not given back.
		o := run(t, sc, p, 0, "daily live model request limit (3 of 3")
		if o.before.HTTP != 2 || o.after.HTTP != 2 || o.after.Requests != 3 || !o.held || o.done {
			t.Fatalf("usage=%+v held=%v done=%v", o.after, o.held, o.done)
		}
	})

	for _, point := range []string{faultpoint.PlanResumeClaimed, faultpoint.PlanResumeHoldReleased} {
		t.Run("operator resume: "+point, func(t *testing.T) {
			sc := newPilot20b(t)
			f := sc.f
			// The parent's panel runs the task to the pending approval and
			// is stopped in order; a second panel dies inside the resume.
			p := sc.create(5)
			f.start(p)
			approval := phase10PendingApproval(t, f.m.pg, strconv.FormatInt(p.ID, 10), "fixture_http_get")
			sc.killPanel(p20cChildSpec{Faultpoint: point, ResumeTask: p.ID, ResumeConfirm: p.Confirm}, nil)
			var status string
			if err := f.m.pg.QueryRowContext(t.Context(), `SELECT status FROM intercept_pending WHERE id=$1`, approval).Scan(&status); err != nil || status != "pending" {
				t.Fatalf("the approval request after the kill inside the resume: %q %v", status, err)
			}
			o := run(t, sc, p, 0, "")
			// Nothing was sent by the dead resume; the same approval request
			// is the one a person answers; the task completes in 5.
			if o.before.HTTP != 3 || o.before.Requests != 3 || o.countsBefore.Pending != 1 {
				t.Fatalf("after the kill: %+v %+v", o.before, o.countsBefore)
			}
			if !o.done || o.after.Requests != 5 || sc.operations.Load() != 1 {
				t.Fatalf("done=%v held=%v usage=%+v target operations=%d", o.done, o.held, o.after, sc.operations.Load())
			}
			var decided string
			if err := f.m.pg.QueryRowContext(t.Context(), `SELECT status||' by '||COALESCE(decided_by,'') FROM intercept_pending WHERE id=$1`, approval).Scan(&decided); err != nil || decided != "allowed by human" {
				t.Fatalf("the original approval request ended as %q (%v)", decided, err)
			}
		})
	}

	t.Run("401: first request closed, second not reserved", func(t *testing.T) {
		sc := newPilot20b(t)
		unauthorizedAt(sc, 3)
		refreshes := sc.f.mock.refresh.Load()
		p := sc.killPanel(p20cChildSpec{Faultpoint: faultpoint.PlanModelResend}, nil)
		o := run(t, sc, p, 0, "")
		if o.before.HTTP != 3 || len(o.before.Rows) != 3 || o.before.Rows[2] != (ledgerRow{"live", "failed", "unauthorized_before_refresh", 1}) || o.before.Unfinished != 0 {
			t.Fatalf("after the kill: %+v", o.before)
		}
		if sc.f.mock.refresh.Load() < refreshes {
			t.Fatal("refresh counter went backwards")
		}
		if o.done || !o.held || o.after.Requests != 5 || sc.operations.Load() != 1 {
			t.Fatalf("done=%v held=%v usage=%+v target operations=%d", o.done, o.held, o.after, sc.operations.Load())
		}
	})

	t.Run("401: second request reserved, not transmitted", func(t *testing.T) {
		sc := newPilot20b(t)
		unauthorizedAt(sc, 3)
		// The fourth reservation of the task is the resend's.
		p := sc.killPanel(p20cChildSpec{Faultpoint: faultpoint.PlanModelReserved, Occurrence: 4}, nil)
		o := run(t, sc, p, 0, "")
		if o.before.HTTP != 3 || len(o.before.Rows) != 4 || o.before.Rows[2].Kind != "unauthorized_before_refresh" || o.before.Rows[3] != (ledgerRow{"live", "sent", "", 2}) {
			t.Fatalf("after the kill: %+v", o.before)
		}
		// One request is left: it brings the GET call; the GET runs once on
		// approval; the worker has no request left to report with.
		if o.done || !o.held || o.after.Requests != 5 || o.after.HTTP != 4 || sc.operations.Load() > 1 {
			t.Fatalf("done=%v held=%v usage=%+v target operations=%d", o.done, o.held, o.after, sc.operations.Load())
		}
	})
}
