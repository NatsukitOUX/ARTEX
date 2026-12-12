package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/google/uuid"
)

// The completion state shown for a task comes from host records and never
// upgrades: a workflow completion is not verified whatever the goal counts
// say, and done alone is not verified without met goals.
func TestTaskCompletionStates(t *testing.T) {
	cases := []struct {
		name              string
		status, endReason string
		goals, met        int
		held              bool
		want              string
	}{
		{"workflow complete, goal open", "done", db.EndReasonWorkflowComplete, 1, 0, false, CompletionWorkflowComplete},
		{"workflow complete is never verified, even with met goals", "done", db.EndReasonWorkflowComplete, 1, 1, false, CompletionWorkflowComplete},
		{"all goals met", "done", "", 2, 2, false, CompletionGoalsVerified},
		{"done with an open goal and no reason (before end reasons)", "done", "", 1, 0, false, ""},
		{"done without goals", "done", "", 0, 0, false, ""},
		{"done by budget wrap-up with met goals", "done", db.EndReasonBudget, 1, 1, false, ""},
		{"held while not finished", "created", "", 1, 0, true, CompletionHeld},
		{"held and paused", "paused", "", 1, 0, true, CompletionHeld},
		{"a finished task is not shown as held", "done", db.EndReasonWorkflowComplete, 1, 0, true, CompletionWorkflowComplete},
		{"timed out and held", "timeout", "", 1, 0, true, ""},
		{"running", "running", "", 1, 0, false, ""},
		{"met goals but still running", "running", "", 1, 1, false, ""},
	}
	for _, c := range cases {
		if got := taskCompletion(c.status, c.endReason, c.goals, c.met, c.held); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

type completionView struct {
	Status     string `json:"status"`
	EndReason  string `json:"end_reason"`
	Completion string `json:"completion"`
	GoalsTotal int    `json:"goals_total"`
	GoalsMet   int    `json:"goals_met"`
}

func (f *pilotFixture) completionOf(id string) (detail, listed completionView) {
	f.t.Helper()
	w := f.do("GET", "/api/tasks/"+id, "", f.token)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &detail) != nil {
		f.t.Fatalf("task detail: %d %s", w.Code, w.Body.String())
	}
	w = f.do("GET", "/api/tasks", "", f.token)
	var list struct {
		Tasks []struct {
			ID string `json:"id"`
			completionView
		} `json:"tasks"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil {
		f.t.Fatalf("task list: %d %s", w.Code, w.Body.String())
	}
	for _, task := range list.Tasks {
		if task.ID == id {
			return detail, task.completionView
		}
	}
	f.t.Fatalf("task %s is not in the list", id)
	return
}

func (f *pilotFixture) plainTask(goal string) (*Task, int64) {
	f.t.Helper()
	task, err := f.m.CreateTaskWithOptions("Phase 20A completion fixture", goal, db.TaskCreateOptions{})
	if err != nil {
		f.t.Fatal(err)
	}
	goalID, err := task.Store.AddGoal(map[string]any{"text": goal}, "fixture")
	if err != nil {
		f.t.Fatal(err)
	}
	return task, goalID
}

// A workflow completion: done with end_reason workflow_complete, recorded by
// exactly one of many concurrent attempts, with the goal still open, no
// finding, one activity line that does not claim a met goal, and the same
// answer after the task is read back from the database.
func TestPhase20AWorkflowCompletionIsDurableAndIdempotent(t *testing.T) {
	f := newPilotFixture(t, false, func(int, pilotRequest, http.ResponseWriter) { t.Error("no model request is expected") })
	task, goalID := f.plainTask("Workflow completion leaves this goal open")
	id, _ := strconv.ParseInt(task.ID, 10, 64)

	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if f.s.engine.completeWorkflow(task, "host records: fixture workflow delivered") {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d concurrent attempts recorded the completion", wins)
	}
	check := func(when string) {
		t.Helper()
		stored, err := f.m.pg.GetTask(id)
		if err != nil || stored == nil || stored.Status != "done" || stored.EndReason != db.EndReasonWorkflowComplete || stored.CompletedAt == nil {
			t.Fatalf("%s: stored task %+v %v", when, stored, err)
		}
		// What a restart would load.
		if reloaded := taskFromPG(stored, nil, nil); reloaded.EndReason != db.EndReasonWorkflowComplete || reloaded.Status != "done" {
			t.Fatalf("%s: reloaded task end_reason=%q status=%q", when, reloaded.EndReason, reloaded.Status)
		}
		var goalState string
		if err := f.m.pg.QueryRowContext(t.Context(), `SELECT state FROM exploration_nodes WHERE id=$1`, goalID).Scan(&goalState); err != nil || goalState != "open" {
			t.Fatalf("%s: goal state %q %v", when, goalState, err)
		}
		var findings, lines, claims int
		if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM findings WHERE task_id=$1`, id).Scan(&findings); err != nil || findings != 0 {
			t.Fatalf("%s: findings %d %v", when, findings, err)
		}
		if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FILTER (WHERE summary LIKE 'Workflow completed; security goal remains unverified.%'),
 count(*) FILTER (WHERE lower(summary) LIKE '%goals met%' OR lower(summary) LIKE '%goals have been met%' OR lower(summary) LIKE '%goal met%')
 FROM activity WHERE exploration_id=$1`, task.Store.ID()).Scan(&lines, &claims); err != nil || lines != 1 || claims != 0 {
			t.Fatalf("%s: completion lines=%d, lines claiming a met goal=%d, err=%v", when, lines, claims, err)
		}
		detail, listed := f.completionOf(task.ID)
		want := completionView{Status: "done", EndReason: db.EndReasonWorkflowComplete, Completion: CompletionWorkflowComplete, GoalsTotal: 1, GoalsMet: 0}
		if detail != want || listed != want {
			t.Fatalf("%s: detail %+v, list %+v, want %+v", when, detail, listed, want)
		}
	}
	check("after the completion")
	first, _ := f.m.pg.GetTask(id)

	// A replay (a second planner round, a restart that re-runs the decision)
	// changes nothing and adds no second activity line.
	for i := 0; i < 3; i++ {
		if f.s.engine.completeWorkflow(task, "host records: fixture workflow delivered") {
			t.Fatal("a replayed completion was recorded again")
		}
	}
	// Nor does a late verified-style status write turn it into something else.
	if won, err := f.m.SetTaskStatusGuarded(task.ID, "done", ""); err != nil || won {
		t.Fatalf("a later guarded completion overwrote it: won=%v err=%v", won, err)
	}
	check("after the replays")
	if again, _ := f.m.pg.GetTask(id); again == nil || !again.CompletedAt.Equal(*first.CompletedAt) {
		t.Fatal("a replay moved the completion time")
	}
}

// A verified completion keeps its meaning: done, empty end reason, shown as
// goals verified only because the goal records say every goal is met. A
// workflow completion arriving afterwards does not relabel it.
func TestPhase20AVerifiedCompletionKeepsItsMeaning(t *testing.T) {
	f := newPilotFixture(t, false, func(int, pilotRequest, http.ResponseWriter) { t.Error("no model request is expected") })
	task, goalID := f.plainTask("This goal is proven by the fixture")

	// Done with the goal still open is not shown as verified.
	if err := f.m.SetTaskStatus(task.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if detail, _ := f.completionOf(task.ID); detail.Completion != "" || detail.EndReason != "" || detail.Status != "done" {
		t.Fatalf("done with an open goal: %+v", detail)
	}
	// The goal record is what makes it verified (prove_goal sets it after its
	// evidence checks; those are tested in the agent package).
	if err := task.Store.SetNodeState(goalID, "met"); err != nil {
		t.Fatal(err)
	}
	want := completionView{Status: "done", Completion: CompletionGoalsVerified, GoalsTotal: 1, GoalsMet: 1}
	if detail, listed := f.completionOf(task.ID); detail != want || listed != want {
		t.Fatalf("verified completion: detail %+v, list %+v", detail, listed)
	}
	if f.s.engine.completeWorkflow(task, "late") {
		t.Fatal("a workflow completion relabelled a verified one")
	}
	if detail, _ := f.completionOf(task.ID); detail != want {
		t.Fatalf("after a late workflow completion: %+v", detail)
	}
}

// The pilot's finish decision, from host records only. It is asked with
// nothing delivered (whatever a planner may have written), with the GET
// delivered, and with further work ready or running.
func TestPhase20APilotFinishNeedsHostRecords(t *testing.T) {
	f := newPilotFixture(t, false, func(int, pilotRequest, http.ResponseWriter) { t.Error("no model request is expected") })
	const target = "http://192.168.122.10:18080/proof"
	p := f.create(target)
	ctx := t.Context()
	task, ok := f.m.Task(strconv.FormatInt(p.ID, 10))
	if !ok {
		t.Fatal("pilot task not loaded")
	}
	no := func(when string) {
		t.Helper()
		if done, reason := f.s.planPilotFinished(ctx, p.ID); done || reason != "" {
			t.Fatalf("%s: finished=%v reason=%q", when, done, reason)
		}
	}
	// A planner that only claims success leaves no record: the answer is no.
	no("nothing delivered")
	if detail, _ := f.completionOf(task.ID); detail.Completion != "" || detail.Status == "done" {
		t.Fatalf("an unstarted pilot: %+v", detail)
	}

	intent, err := task.Store.AddIntent(map[string]any{"summary": "Make the approved GET"}, 0, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if won, err := task.Store.ClaimIntent(intent, "fixture-worker"); err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	const session = "exp-worker"
	input := fmt.Sprintf(`{"url":%q}`, target)
	if _, err := f.m.pg.StoreChatGPTPlanModelResponse(ctx, p.ID, session, uuid.New(), []byte(`{"role":"assistant"}`), "tool_use",
		[]db.ChatGPTPlanToolCall{{ToolUseID: "call_get", ToolName: "fixture_http_get", Input: input}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.pg.BeginChatGPTPlanToolCall(ctx, p.ID, session, "call_get", "fixture_http_get", []byte(input), intent); err != nil {
		t.Fatal(err)
	}
	if err := f.m.pg.ClaimChatGPTPlanPilotGET(ctx, p.ID, intent, "call_get", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	no("claimed, approved, not dispatched, still executing")
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_tool_calls SET dispatched=true WHERE task_id=$1 AND tool_use_id='call_get'`, p.ID); err != nil {
		t.Fatal(err)
	}
	no("dispatched, still executing")
	if err := f.m.pg.CompleteChatGPTPlanToolCall(ctx, p.ID, session, "call_get", []byte(`{"content":"body"}`), false); err != nil {
		t.Fatal(err)
	}
	no("call completed, intent still running")
	if err := task.Store.SetIntentState(intent, "done"); err != nil {
		t.Fatal(err)
	}
	if done, reason := f.s.planPilotFinished(ctx, p.ID); !done || reason != planPilotFinishedReason {
		t.Fatalf("delivered and done: finished=%v reason=%q", done, reason)
	}
	// More work appears: ready, then running. Neither is a finished workflow.
	extra, err := task.Store.AddIntent(map[string]any{"summary": "Something further"}, 0, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	no("additional work ready")
	if won, err := task.Store.ClaimIntent(extra, "fixture-worker"); err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	no("additional work running")
	if err := task.Store.SetIntentState(extra, "done"); err != nil {
		t.Fatal(err)
	}
	if done, _ := f.s.planPilotFinished(ctx, p.ID); !done {
		t.Fatal("finished again once the further work is done")
	}
	// The reason says what was not proven, and no code path here closed a goal.
	if !strings.Contains(planPilotFinishedReason, "No goal was proven") || strings.Contains(strings.ToLower(planPilotFinishedReason), "goals met") {
		t.Fatalf("finish reason: %q", planPilotFinishedReason)
	}
	if open, err := task.Store.HasOpenGoal(); err != nil || !open {
		t.Fatalf("the pilot goal: open=%v err=%v", open, err)
	}

	// A held guarded task is shown as held, not as finished.
	if err := f.m.pg.HoldChatGPTPlanTask(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if detail, listed := f.completionOf(task.ID); detail.Completion != CompletionHeld || listed.Completion != CompletionHeld {
		t.Fatalf("held pilot: detail %+v, list %+v", detail, listed)
	}
}

// The cancel cause of a workflow completion is its own, and is not one the
// engine treats as a pause.
func TestPhase20AWorkflowCancelCause(t *testing.T) {
	if taskExecutionPaused(agent.AbortWorkflowComplete) {
		t.Fatal("a workflow completion is treated as a pause")
	}
	if agent.AbortWorkflowComplete.Code != "workflow_complete" || agent.AbortWorkflowComplete.Code == agent.AbortGoalMet.Code {
		t.Fatalf("cause code %q", agent.AbortWorkflowComplete.Code)
	}
}
