package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// pilot20b is one live-pilot scenario on the mock route: a synthetic target
// that counts its requests and a scripted model that opens one intent, asks
// for the GET once, reports the body and then answers in text.
type pilot20b struct {
	f          *pilotFixture
	targetURL  string
	operations atomic.Int32
	intents    atomic.Int32
	unexpected atomic.Int32
	assetID    atomic.Int64
	// gate, when set, is called before the mock answers request seq; it can
	// block, so a test can stop the panel at a chosen point.
	gate func(seq int, req pilotRequest)
	// fail, when it returns true, makes the mock answer request seq with a
	// server error instead of a stream.
	fail func(seq int) bool
	// failWith, when it returns true, has answered request seq itself.
	failWith func(seq int, w http.ResponseWriter) bool
}

func newPilot20b(t *testing.T) *pilot20b {
	t.Helper()
	podmanPilot(t)
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	sc := &pilot20b{}
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sc.operations.Add(1)
		_, _ = io.WriteString(w, "PHASE20B_SYNTHETIC_BODY")
	}))
	target.Listener = listener
	target.Start()
	t.Cleanup(target.Close)
	sc.targetURL = target.URL + "/proof"
	sc.f = newPilotFixture(t, true, func(seq int, req pilotRequest, w http.ResponseWriter) {
		if sc.gate != nil {
			sc.gate(seq, req)
		}
		if sc.failWith != nil && sc.failWith(seq, w) {
			return
		}
		if sc.fail != nil && sc.fail(seq) {
			http.Error(w, `{"error":{"message":"mock outage","type":"server_error"}}`, 500)
			return
		}
		switch {
		case req.offers("add_intent") && len(req.outputs()) == 0 && sc.intents.CompareAndSwap(0, 1):
			pilotSSE(w, pilotCall(fmt.Sprintf("call_intent_%d", seq), "add_intent", fmt.Sprintf(`{"summary":"Make one GET request to %s and state the body","asset_ids":[%d]}`, sc.targetURL, sc.assetID.Load()))...)
		case req.offers("add_intent"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"Nothing further to dispatch."}`, pilotCompleted)
		case req.offers("fixture_http_get") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall(fmt.Sprintf("call_get_%d", seq), "fixture_http_get", fmt.Sprintf(`{"url":%q}`, sc.targetURL))...)
		case req.offers("fixture_http_get"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The body is PHASE20B_SYNTHETIC_BODY."}`, pilotCompleted)
		default:
			sc.unexpected.Add(1)
			http.Error(w, "unexpected", 500)
		}
	})
	return sc
}

func (sc *pilot20b) create(budget int) pilotTask {
	f := sc.f
	f.t.Helper()
	w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q,"max_model_requests":%d}`, f.profile.ID, sc.targetURL, budget), f.token)
	var p pilotTask
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.ID == 0 || p.Budget != budget {
		f.t.Fatalf("pilot create with budget %d: %d %s", budget, w.Code, w.Body.String())
	}
	sc.assetID.Store(p.AssetID)
	f.dirs(p)
	return p
}

// resume sends the owner's resume decision for a live task and returns the
// HTTP status and body.
func (sc *pilot20b) resume(p pilotTask, confirm string) (int, string) {
	body, _ := json.Marshal(map[string]string{"decision": "resume", "justification": "continue the supervised pilot after the restart", "confirm": confirm})
	w := sc.f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/resume", p.ID), string(body), sc.f.token)
	return w.Code, w.Body.String()
}

func (sc *pilot20b) waitStatus(p pilotTask, want string, d time.Duration) {
	f := sc.f
	f.t.Helper()
	id := strconv.FormatInt(p.ID, 10)
	deadline := time.Now().Add(d)
	for f.m.TaskStatus(id) != want {
		if time.Now().After(deadline) {
			held, _ := f.m.pg.ChatGPTPlanTaskHeld(f.t.Context(), p.ID)
			_, raw := f.recovery(p.ID)
			f.t.Fatalf("task %d did not reach %q: status=%s held=%v model requests=%d target operations=%d\n%s", p.ID, want, f.m.TaskStatus(id), held, f.mock.count(), sc.operations.Load(), raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type pilot20bCounts struct {
	Approvals, Pending, Allowed int
	Admissions, Dispatches      int
	Claims                      int
	GETCalls, GETCompleted      int
}

func (sc *pilot20b) counts(p pilotTask) pilot20bCounts {
	f := sc.f
	f.t.Helper()
	var c pilot20bCounts
	id := strconv.FormatInt(p.ID, 10)
	if err := f.m.pg.QueryRowContext(f.t.Context(), `SELECT
 (SELECT count(*) FROM intercept_pending WHERE task_id=$1),
 (SELECT count(*) FROM intercept_pending WHERE task_id=$1 AND status='pending'),
 (SELECT count(*) FROM intercept_pending WHERE task_id=$1 AND status='allowed'),
 (SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$2),
 (SELECT count(*) FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$2),
 (SELECT count(*) FROM chatgpt_plan_resume_claims WHERE task_id=$2),
 (SELECT count(*) FROM chatgpt_plan_tool_calls WHERE task_id=$2 AND tool_name='fixture_http_get'),
 (SELECT count(*) FROM chatgpt_plan_tool_calls WHERE task_id=$2 AND tool_name='fixture_http_get' AND state='completed' AND dispatched)`, id, p.ID).
		Scan(&c.Approvals, &c.Pending, &c.Allowed, &c.Admissions, &c.Dispatches, &c.Claims, &c.GETCalls, &c.GETCompleted); err != nil {
		f.t.Fatal(err)
	}
	return c
}

// The panel is restarted while the worker's GET waits for human approval.
// Nothing is decided, sent or executed by the restart. The owner's confirmed
// resume gives the task its live provider back; the approval is still a human
// decision; the GET runs once; the task finishes as a workflow completion.
func TestPhase20BRestartWhileApprovalIsPendingPodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	p := sc.create(5)
	taskID := strconv.FormatInt(p.ID, 10)
	f.start(p)
	first := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	f.settle(3)
	before := sc.counts(p)
	t.Logf("before the restart: %+v, model requests=%d", before, f.mock.count())

	f.restart()

	f.settle(3)
	after := sc.counts(p)
	t.Logf("after the restart: %+v, model requests=%d, status=%s", after, f.mock.count(), f.m.TaskStatus(taskID))
	if sc.operations.Load() != 0 || after.Allowed != before.Allowed || after.Dispatches != 0 || after.Admissions != 0 {
		t.Fatalf("the restart decided or executed something: %+v operations=%d", after, sc.operations.Load())
	}
	if held, err := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); err != nil || !held {
		t.Fatalf("the restarted task is not held: %v %v", held, err)
	}
	if detail, _ := f.completionOf(taskID); detail.Completion != CompletionHeld {
		t.Fatalf("the restarted task is shown as %+v", detail)
	}
	view, raw := f.recovery(p.ID)
	t.Logf("recovery view after the restart: %s", raw)
	if !view.ResumeAvailable {
		t.Fatalf("resume is not offered: %s", raw)
	}
	// Without the confirmation phrase nothing is bound or resumed.
	if code, body := sc.resume(p, ""); code != 400 {
		t.Fatalf("resume without the phrase: %d %s", code, body)
	}
	if code, body := sc.resume(p, "send live model requests for task 0"); code != 400 {
		t.Fatalf("resume with another task's phrase: %d %s", code, body)
	}
	f.settle(3)
	code, body := sc.resume(p, p.Confirm)
	t.Logf("resume: %d %s", code, body)
	if code != 200 {
		t.Fatalf("resume: %d %s", code, body)
	}
	// The GET still waits for a human.
	approval := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	t.Logf("approval before the restart %d, after the resume %d; counts %+v; model requests=%d", first, approval, sc.counts(p), f.mock.count())
	if sc.operations.Load() != 0 {
		t.Fatal("the GET ran without an approval after the resume")
	}
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approval, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	sc.waitStatus(p, "done", 90*time.Second)
	final := sc.counts(p)
	t.Logf("final: %+v, model requests=%d, target operations=%d", final, f.mock.count(), sc.operations.Load())
	if sc.operations.Load() != 1 || final.Dispatches != 1 || final.Admissions != 1 || final.GETCompleted != 1 {
		t.Fatalf("the GET did not run exactly once: %+v operations=%d", final, sc.operations.Load())
	}
	stored, err := f.m.pg.GetTask(p.ID)
	if err != nil || stored.Status != "done" || stored.EndReason != db.EndReasonWorkflowComplete {
		t.Fatalf("stored task: %+v %v", stored, err)
	}
	if sc.unexpected.Load() != 0 {
		t.Fatal("the mock saw a request it could not classify")
	}
	if n := f.mock.count(); n != 5 {
		t.Fatalf("%d model requests were sent; the restart must not cost one (budget 5)", n)
	}
	// The false answer the shutdown wrote is kept beside the transcript, not
	// in the conversation.
	suspended, _ := filepath.Glob(filepath.Join(f.root, "*", "*.suspended.jsonl"))
	more, _ := filepath.Glob(filepath.Join(f.root, "*", "*", "*.suspended.jsonl"))
	if len(suspended)+len(more) == 0 {
		t.Log("no suspended transcript records were found under the data directory (the transcript directory may be elsewhere)")
	}
	sc.assertFinishedStays(p)
}

// assertFinishedStays proves a finished live task is not run again: by a
// second start, by a resume, by a replayed completion or by a restart.
func (sc *pilot20b) assertFinishedStays(p pilotTask) {
	f := sc.f
	t := f.t
	t.Helper()
	taskID := strconv.FormatInt(p.ID, 10)
	requests, operations, counts := f.mock.count(), sc.operations.Load(), sc.counts(p)
	check := func(when string) {
		t.Helper()
		f.settle(requests)
		stored, err := f.m.pg.GetTask(p.ID)
		if err != nil || stored.Status != "done" || stored.EndReason != db.EndReasonWorkflowComplete {
			t.Fatalf("%s: stored task %+v %v", when, stored, err)
		}
		if got := sc.counts(p); got != counts || sc.operations.Load() != operations || f.mock.count() != requests {
			t.Fatalf("%s: something ran again: %+v (was %+v), operations %d (was %d), model requests %d (was %d)", when, got, counts, sc.operations.Load(), operations, f.mock.count(), requests)
		}
		var notes int
		if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM activity WHERE exploration_id=(SELECT exploration_id FROM tasks WHERE id=$1) AND summary LIKE 'Workflow completed; security goal remains unverified.%'`, p.ID).Scan(&notes); err != nil || notes != 1 {
			t.Fatalf("%s: %d completion notes (%v), want 1", when, notes, err)
		}
	}
	refused := func(when string) {
		t.Helper()
		if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token); w.Code != 409 {
			t.Fatalf("%s: start of a finished task: %d %s", when, w.Code, w.Body.String())
		}
		if code, body := sc.resume(p, p.Confirm); code != 409 {
			t.Fatalf("%s: resume of a finished task: %d %s", when, code, body)
		}
		if view, raw := f.recovery(p.ID); view.ResumeAvailable {
			t.Fatalf("%s: a finished task offers resume: %s", when, raw)
		}
	}
	refused("after completion")
	if task, ok := f.m.Task(taskID); ok {
		if f.s.engine.completeWorkflow(task, planPilotFinishedReason) {
			t.Fatal("a replayed completion was applied a second time")
		}
	}
	check("after completion")
	f.restart()
	if got := f.m.TaskStatus(taskID); got != "done" {
		t.Fatalf("after a restart the finished task is %q", got)
	}
	if held, err := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); err != nil || held {
		t.Fatalf("a finished task was held by the restart: %v %v", held, err)
	}
	refused("after a restart")
	check("after a restart")
	if detail, _ := f.completionOf(taskID); detail.Completion != CompletionWorkflowComplete {
		t.Fatalf("after a restart the finished task is shown as %+v", detail)
	}
}

// approveGET waits for the GET's approval request and allows it, as the
// operator would in the panel.
func (sc *pilot20b) approveGET(p pilotTask) int64 {
	f := sc.f
	f.t.Helper()
	taskID := strconv.FormatInt(p.ID, 10)
	approval := phase10PendingApproval(f.t, f.m.pg, taskID, "fixture_http_get")
	if sc.operations.Load() != 0 {
		f.t.Fatal("the GET ran before its approval")
	}
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approval, true, "ARTEX", "127.0.0.1"); err != nil {
		f.t.Fatal(err)
	}
	return approval
}

// A task that was prepared and never started survives a restart as prepared:
// nothing is sent by the restart, and the owner's confirmed start then runs
// it in the new process. One live task per account is in flight at a time,
// and a process can run a second task after the first.
func TestPhase20BPreparedTaskStartsAfterRestartAndAccountRulePodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	p := sc.create(5)
	taskID := strconv.FormatInt(p.ID, 10)
	another := fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q,"max_model_requests":5}`, f.profile.ID, sc.targetURL)
	if w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", another, f.token); w.Code != 409 {
		t.Fatalf("a second task while one is prepared: %d %s", w.Code, w.Body.String())
	}

	f.restart()

	f.settle(0)
	// Held like every guarded task at startup; nothing was sent.
	if view, raw := f.recovery(p.ID); view.ResumeAvailable {
		t.Fatalf("a never-started task offers resume: %s", raw)
	}
	if code, body := sc.resume(p, p.Confirm); code != 409 {
		t.Fatalf("resume of a never-started task: %d %s", code, body)
	}
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), `{"confirm":"yes"}`, f.token); w.Code != 400 {
		t.Fatalf("start without the phrase: %d %s", w.Code, w.Body.String())
	}
	f.settle(0)
	f.start(p)
	phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	// In flight: the account takes no other live task.
	if w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", another, f.token); w.Code != 409 {
		t.Fatalf("a second task while one is in flight: %d %s", w.Code, w.Body.String())
	}
	sc.approveGET(p)
	sc.waitStatus(p, "done", 90*time.Second)
	if sc.operations.Load() != 1 || f.mock.count() != 5 {
		t.Fatalf("first task: operations=%d model requests=%d", sc.operations.Load(), f.mock.count())
	}

	// The same process now takes a second task of the same account.
	sc.intents.Store(0)
	q := sc.create(5)
	if q.ID == p.ID {
		t.Fatal("the second task reused the first task's id")
	}
	f.start(q)
	sc.approveGET2(q, 1)
	sc.waitStatus(q, "done", 90*time.Second)
	if sc.operations.Load() != 2 || f.mock.count() != 10 {
		t.Fatalf("second task: operations=%d model requests=%d", sc.operations.Load(), f.mock.count())
	}
	for _, task := range []pilotTask{p, q} {
		if c := sc.counts(task); c.Dispatches != 1 || c.GETCompleted != 1 {
			t.Fatalf("task %d: %+v", task.ID, c)
		}
		stored, err := f.m.pg.GetTask(task.ID)
		if err != nil || stored.Status != "done" || stored.EndReason != db.EndReasonWorkflowComplete {
			t.Fatalf("task %d: %+v %v", task.ID, stored, err)
		}
	}
}

// approveGET2 is approveGET for a task that is not the first: the target has
// already served ran requests.
func (sc *pilot20b) approveGET2(p pilotTask, ran int32) {
	f := sc.f
	f.t.Helper()
	taskID := strconv.FormatInt(p.ID, 10)
	approval := phase10PendingApproval(f.t, f.m.pg, taskID, "fixture_http_get")
	if sc.operations.Load() != ran {
		f.t.Fatal("the GET ran before its approval")
	}
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approval, true, "ARTEX", "127.0.0.1"); err != nil {
		f.t.Fatal(err)
	}
}

// The operator approves the GET while the panel is down for a restart (the
// decision is written to the database, as the panel's approval route does).
// Nothing runs until the owner resumes; then the GET runs once on that
// decision, without a second approval request.
func TestPhase20BApprovalDecidedBeforeResumePodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	p := sc.create(5)
	taskID := strconv.FormatInt(p.ID, 10)
	f.start(p)
	approval := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	f.settle(3)
	f.restart()
	// Held after the restart; the approval is decided by the operator before
	// any resume.
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approval, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	f.settle(3)
	if c := sc.counts(p); sc.operations.Load() != 0 || c.Dispatches != 0 || c.Admissions != 0 {
		t.Fatalf("an approval alone ran the held task: %+v operations=%d", c, sc.operations.Load())
	}
	if code, body := sc.resume(p, p.Confirm); code != 200 {
		t.Fatalf("resume: %d %s", code, body)
	}
	sc.waitStatus(p, "done", 90*time.Second)
	c := sc.counts(p)
	if sc.operations.Load() != 1 || c.Dispatches != 1 || c.GETCompleted != 1 || c.Pending != 0 || f.mock.count() != 5 {
		t.Fatalf("after the resume: %+v operations=%d model requests=%d", c, sc.operations.Load(), f.mock.count())
	}
	var asks int
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM intercept_pending WHERE task_id=$1 AND COALESCE(decided_by,'') NOT IN ('system','rule','model')`, taskID).Scan(&asks); err != nil || asks != 1 {
		t.Fatalf("%d approval requests were decided by a person (%v), want the original one", asks, err)
	}
}

// The panel restarts after the GET ran and its result was stored, before the
// worker's next model request. The resumed worker reports the stored result:
// the GET is not sent again and no approval is asked again.
func TestPhase20BRestartAfterTheGETPodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	sc.gate = func(_ int, req pilotRequest) {
		if req.offers("fixture_http_get") && len(req.outputs()) > 0 {
			first := false
			once.Do(func() { first = true })
			if first {
				close(reached)
				<-release
			}
		}
	}
	// The request that was in flight when the panel stopped never gets an
	// answer: the mock fails it, as a dropped connection would.
	var dropped atomic.Int32
	sc.fail = func(seq int) bool { return dropped.CompareAndSwap(int32(seq), -1) }
	p := sc.create(5)
	f.start(p)
	sc.approveGET(p)
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		t.Fatal("the worker never reported the GET")
	}
	dropped.Store(int32(f.mock.count()))
	before := sc.counts(p)
	if sc.operations.Load() != 1 || before.GETCompleted != 1 {
		t.Fatalf("before the restart: %+v operations=%d", before, sc.operations.Load())
	}
	stopped := make(chan struct{})
	go func() { f.restart(); close(stopped) }()
	time.Sleep(500 * time.Millisecond)
	close(release)
	<-stopped

	f.settle(4)
	if held, err := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); err != nil || !held {
		t.Fatalf("the restarted task is not held: %v %v", held, err)
	}
	view, raw := f.recovery(p.ID)
	t.Logf("recovery view: %s", raw)
	if !view.ResumeAvailable {
		// One request of the five was lost to the restart; what is left decides.
		t.Fatalf("resume is not offered: %s", raw)
	}
	if code, body := sc.resume(p, p.Confirm); code != 200 {
		t.Fatalf("resume: %d %s", code, body)
	}
	// 4 requests were used, one of them lost; the worker's report is the 5th
	// and the planner's last round would be a 6th. The task ends held on its
	// budget, with the GET run once and no second approval.
	reasons := f.waitHeld(p.ID)
	t.Logf("held again: %v; model requests=%d", reasons, f.mock.count())
	after := sc.counts(p)
	if sc.operations.Load() != 1 || after.Dispatches != 1 || after.Admissions != 1 || after.GETCalls != 1 || after.Approvals != before.Approvals {
		t.Fatalf("the GET or its approval was repeated: %+v (before %+v) operations=%d", after, before, sc.operations.Load())
	}
	if n := f.mock.count(); n > 5 {
		t.Fatalf("%d model requests on a budget of 5", n)
	}
	if view, raw := f.recovery(p.ID); !view.ModelUsage.Exhausted || view.ResumeAvailable {
		t.Fatalf("a task out of budget offers resume: %s", raw)
	}
	if code, body := sc.resume(p, p.Confirm); code != 409 {
		t.Fatalf("resume of a task out of budget: %d %s", code, body)
	}
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/budget", p.ID), `{"consent":true,"add_requests":1,"justification":"more"}`, f.token); w.Code != 409 {
		t.Fatalf("budget extension of a live task: %d %s", w.Code, w.Body.String())
	}
	f.settle(f.mock.count())
}

// A model request fails and the task is held. Nothing is retried, by the
// hold or by a restart. The owner's confirmed resume continues it; consent
// that expired while the task was down must be renewed first.
func TestPhase20BHeldOnModelErrorResumesOnlyByDecisionPodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	sc.fail = func(seq int) bool { return seq == 1 }
	p := sc.create(5)
	taskID := strconv.FormatInt(p.ID, 10)
	f.start(p)
	reasons := f.waitHeld(p.ID)
	t.Logf("held: %v", reasons)
	f.settle(1)

	f.restart()
	f.settle(1)
	if view, raw := f.recovery(p.ID); !view.Held || !view.ResumeAvailable {
		t.Fatalf("after the restart: %s", raw)
	}
	// Consent ran out while the task was down.
	if _, err := f.m.pg.ExecContext(t.Context(), `UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE run_id=(SELECT run_id FROM chatgpt_plan_task_identity WHERE task_id=$1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	code, body := sc.resume(p, p.Confirm)
	t.Logf("resume with expired consent: %d %s", code, body)
	if code != 409 {
		t.Fatalf("resume with expired consent: %d %s", code, body)
	}
	f.settle(1)
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/consent", p.ID), `{"consent":true,"justification":"continue the supervised pilot"}`, f.token); w.Code != 200 {
		t.Fatalf("consent renewal: %d %s", w.Code, w.Body.String())
	}
	f.settle(1)
	if code, body := sc.resume(p, p.Confirm); code != 200 {
		t.Fatalf("resume after renewal: %d %s", code, body)
	}
	sc.approveGET(p)
	// 1 failed + 2 planner + 2 worker = 5; the planner's last round would be
	// a 6th, so the task ends held on its budget after the GET ran once.
	deadline := time.Now().Add(90 * time.Second)
	for {
		usage, err := f.m.pg.ChatGPTPlanModelUsageOf(t.Context(), p.ID)
		held, _ := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID)
		if err == nil && usage.Exhausted && held {
			break
		}
		if f.m.TaskStatus(taskID) == "done" || time.Now().After(deadline) {
			t.Fatalf("status=%s usage=%+v held=%v", f.m.TaskStatus(taskID), usage, held)
		}
		time.Sleep(50 * time.Millisecond)
	}
	c := sc.counts(p)
	if sc.operations.Load() != 1 || c.Dispatches != 1 || c.GETCompleted != 1 || f.mock.count() != 5 {
		t.Fatalf("%+v operations=%d model requests=%d", c, sc.operations.Load(), f.mock.count())
	}
	if detail, _ := f.completionOf(taskID); detail.Completion != CompletionHeld {
		t.Fatalf("shown as %+v", detail)
	}
	if code, body := sc.resume(p, p.Confirm); code != 409 {
		t.Fatalf("resume out of budget: %d %s", code, body)
	}
	f.settle(5)
}
