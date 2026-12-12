package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	f.boot()
	note := filepath.Join(spec.Root, "p20c-child.json")
	var task pilotTask
	write := func(reached string) {
		b, _ := json.Marshal(p20cChildTask{Task: task, Reached: reached})
		tmp := note + ".tmp"
		_ = os.WriteFile(tmp, b, 0o600)
		_ = os.Rename(tmp, note)
	}
	w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q,"max_model_requests":5}`, spec.ProfileID, spec.TargetURL), f.token)
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &task) != nil || task.ID == 0 {
		t.Fatalf("child: pilot create: %d %s", w.Code, w.Body.String())
	}
	taskID := strconv.FormatInt(task.ID, 10)
	write("")
	faultpoint.Set(func(name, detail string) {
		if name != spec.Faultpoint || (detail != planPilotHTTPTool && detail != taskID) {
			return
		}
		write(name)
		// No deferred call, no shutdown handler, no flushed buffer.
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	})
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
	f := sc.f
	t := f.t
	t.Helper()
	// The parent's own panel goes away first: one panel per data directory.
	f.stop()
	spec, _ := json.Marshal(p20cChildSpec{Root: f.root, RunnerURL: f.runnerURL, PlanRouteURL: f.planRouteURL, OAuthURL: f.oauthURL, TargetURL: sc.targetURL,
		Faultpoint: point, ProfileID: f.profile.ID, ApproveGET: approve})
	cmd := exec.Command(os.Args[0], "-test.run=^TestPhase20CKillChild$", "-test.count=1", "-test.timeout=150s")
	// ARTEX_P17E_CHILD tells the package's TestMain that this process is a
	// panel started by a harness: it uses the database its parent selected
	// and does not wait for the package lock the parent holds.
	cmd.Env = append(os.Environ(), p20cChildEnv+"="+string(spec), "ARTEX_P17E_CHILD=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	killed := errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signaled() && exit.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
	raw, rerr := os.ReadFile(filepath.Join(f.root, "p20c-child.json"))
	var left p20cChildTask
	if rerr == nil {
		_ = json.Unmarshal(raw, &left)
	}
	if !killed || left.Reached != point || left.Task.ID == 0 {
		tail := string(out)
		if len(tail) > 6000 {
			tail = tail[len(tail)-6000:]
		}
		t.Fatalf("the child was not killed at %s (err=%v, reached=%q, task=%d)\n%s", point, err, left.Reached, left.Task.ID, tail)
	}
	sc.assetID.Store(left.Task.AssetID)
	f.start2()
	return left.Task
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
