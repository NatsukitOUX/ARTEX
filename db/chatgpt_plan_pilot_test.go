package db

import (
	"database/sql"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// The single GET of a pilot task is a database fact: one claim, taken once by
// one caller, never released, and the only execution the task can be admitted.
func TestPlanPilotTaskAdmitsExactlyOneClaimedExecution(t *testing.T) {
	d, task, intent, _, _ := planActionFixture(t)
	ctx := t.Context()
	ip := netip.MustParseAddr("192.0.2.10")
	const target = "http://192.0.2.10:8080/proof"
	digest, other := strings.Repeat("a", 64), strings.Repeat("b", 64)

	if p, err := d.ChatGPTPlanPilotTaskOf(ctx, task.ID); err != nil || p != nil {
		t.Fatalf("an ordinary guarded task is a pilot: %+v %v", p, err)
	}
	for name, url := range map[string]string{"https": "https://192.0.2.10/", "empty": "", "no scheme": "192.0.2.10/proof"} {
		if err := d.CreateChatGPTPlanPilotTask(ctx, task.ID, url, ip, "ARTEX"); err == nil {
			t.Fatalf("%s target accepted", name)
		}
	}
	if err := d.CreateChatGPTPlanPilotTask(ctx, task.ID, target, ip, "ARTEX"); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateChatGPTPlanPilotTask(ctx, task.ID, "http://192.0.2.11/", netip.MustParseAddr("192.0.2.11"), "ARTEX"); err == nil {
		t.Fatal("a pilot task was marked twice")
	}
	p, err := d.ChatGPTPlanPilotTaskOf(ctx, task.ID)
	if err != nil || p == nil || p.TargetURL != target || p.TargetIP != ip || p.Claimed || p.PreparedBy != "ARTEX" {
		t.Fatalf("pilot record: %+v %v", p, err)
	}
	for name, stmt := range map[string]string{
		"target url": `UPDATE chatgpt_plan_pilot_tasks SET target_url='http://192.0.2.99/' WHERE task_id=$1`,
		"target ip":  `UPDATE chatgpt_plan_pilot_tasks SET target_ip='192.0.2.99' WHERE task_id=$1`,
		"owner":      `UPDATE chatgpt_plan_pilot_tasks SET prepared_by='other' WHERE task_id=$1`,
		"delete":     `DELETE FROM chatgpt_plan_pilot_tasks WHERE task_id=$1`,
	} {
		if _, err := d.Exec(stmt, task.ID); err == nil {
			t.Fatalf("pilot record changed: %s", name)
		}
	}

	// Before the claim, no execution of the task is admitted at all.
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, uuid.NewString(), digest, 1); err == nil {
		t.Fatal("an execution was admitted without the GET claim")
	}

	for name, c := range map[string][3]any{"no intent": {int64(0), "call", digest}, "no tool call": {intent, "", digest}, "bad digest": {intent, "call", "abc"}} {
		if err := d.ClaimChatGPTPlanPilotGET(ctx, task.ID, c[0].(int64), c[1].(string), c[2].(string)); err == nil || errors.Is(err, ErrChatGPTPlanPilotGETUsed) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Twenty concurrent dispatches, distinct tool calls and intents: one wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := []int{}, 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := d.ClaimChatGPTPlanPilotGET(ctx, task.ID, intent+int64(i%2), "call_"+uuid.NewString(), digest)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won = append(won, i)
			case errors.Is(err, ErrChatGPTPlanPilotGETUsed):
				refused++
			default:
				t.Errorf("claim %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 || refused != 19 {
		t.Fatalf("claims won=%v refused=%d", won, refused)
	}
	p, err = d.ChatGPTPlanPilotTaskOf(ctx, task.ID)
	if err != nil || !p.Claimed || p.RequestDigest != digest || p.ToolUseID == "" || p.IntentID != intent+int64(won[0]%2) {
		t.Fatalf("claimed record: %+v %v", p, err)
	}
	// The claim is not released, re-taken or rewritten, by the API or by SQL.
	if err := d.ClaimChatGPTPlanPilotGET(ctx, task.ID, p.IntentID, p.ToolUseID, digest); !errors.Is(err, ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("the same call claimed twice: %v", err)
	}
	for name, stmt := range map[string]string{
		"release": `UPDATE chatgpt_plan_pilot_tasks SET get_claimed_at=NULL, get_intent_id=NULL, get_tool_use_id=NULL, get_request_digest=NULL WHERE task_id=$1`,
		"re-aim":  `UPDATE chatgpt_plan_pilot_tasks SET get_request_digest=repeat('b',64) WHERE task_id=$1`,
		"re-time": `UPDATE chatgpt_plan_pilot_tasks SET get_claimed_at=now() WHERE task_id=$1`,
	} {
		if _, err := d.Exec(stmt, task.ID); err == nil {
			t.Fatalf("claim changed: %s", name)
		}
	}
	// Only the claimed execution is admitted: same intent, same request.
	if p.IntentID == intent {
		if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, uuid.NewString(), other, 1); err == nil {
			t.Fatal("a different request was admitted under the claim")
		}
		if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, uuid.NewString(), digest, 1); err != nil {
			t.Fatalf("the claimed execution was not admitted: %v", err)
		}
		if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, uuid.NewString(), digest, 1); err == nil {
			t.Fatal("the claimed execution was admitted twice")
		}
	} else if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, uuid.NewString(), digest, 1); err == nil {
		t.Fatal("another intent was admitted under the claim")
	}
	var admissions int
	if err := d.QueryRow(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, task.ID).Scan(&admissions); err != nil || admissions > 1 {
		t.Fatalf("admissions=%d %v", admissions, err)
	}
	// A task that is not a pilot is untouched by any of this.
	_, plain, plainIntent, _, _ := planActionFixture(t)
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, plain.ID, plain.ID, plain.ExplorationID, plainIntent); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(ctx, plain.ID, plainIntent, uuid.NewString(), digest, 1); err != nil {
		t.Fatalf("an ordinary guarded admission was refused: %v", err)
	}
	if err := d.ClaimChatGPTPlanPilotGET(ctx, plain.ID, plainIntent, "call", digest); !errors.Is(err, ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("a claim on a task that is not a pilot: %v", err)
	}
}

// A pilot's GET counts as delivered only from host records: a claim, a tool
// call that was dispatched and completed, and a finished intent. Each missing
// part answers no.
func TestPlanPilotGETDeliveredNeedsEveryRecord(t *testing.T) {
	d, task, intent, _, _ := planActionFixture(t)
	ctx := t.Context()
	const session = "exp-worker"
	no := func(when string) {
		t.Helper()
		if ok, err := d.ChatGPTPlanPilotGETDelivered(ctx, task.ID); err != nil || ok {
			t.Fatalf("%s: delivered=%v err=%v", when, ok, err)
		}
	}
	no("not a pilot task")
	if err := d.CreateChatGPTPlanPilotTask(ctx, task.ID, "http://192.0.2.10:8080/proof", netip.MustParseAddr("192.0.2.10"), "ARTEX"); err != nil {
		t.Fatal(err)
	}
	no("no claim")
	planStoreCall(t, d, task.ID, session, "call_get", "fixture_http_get", `{"url":"http://192.0.2.10:8080/proof"}`)
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_get", "fixture_http_get", []byte(`{"url":"http://192.0.2.10:8080/proof"}`), intent); err != nil {
		t.Fatal(err)
	}
	if err := d.ClaimChatGPTPlanPilotGET(ctx, task.ID, intent, "call_get", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	no("claimed, call still executing")
	if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_get", []byte(`{"content":"body"}`), false); err != nil {
		t.Fatal(err)
	}
	// Completed without ever having been dispatched to the sandbox, and the
	// intent is not done either.
	no("completed but never dispatched")
	if _, err := d.Exec(`UPDATE exploration_nodes SET state='done' WHERE id=$1`, intent); err != nil {
		t.Fatal(err)
	}
	no("intent done, call never dispatched")
}

// The delivered-GET check, state by state. Only one combination answers yes:
// claimed, dispatched, completed without error, originating intent done.
func TestPlanPilotGETDeliveredStateMatrix(t *testing.T) {
	const session = "exp-worker"
	const input = `{"url":"http://192.0.2.10:8080/proof"}`
	cases := []struct {
		name        string
		dispatched  bool
		outcome     string // "", "ok", "error", "uncertain"
		intentState string
		want        bool
	}{
		{"delivered", true, "ok", "done", true},
		{"approved call never dispatched", false, "ok", "done", false},
		{"call still executing", true, "", "done", false},
		{"call failed", true, "error", "done", false},
		{"call outcome uncertain", true, "uncertain", "done", false},
		{"intent still running", true, "ok", "running", false},
		{"intent open again", true, "ok", "open", false},
		{"intent blocked", true, "ok", "blocked", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, task, intent, _, _ := planActionFixture(t)
			ctx := t.Context()
			if err := d.CreateChatGPTPlanPilotTask(ctx, task.ID, "http://192.0.2.10:8080/proof", netip.MustParseAddr("192.0.2.10"), "ARTEX"); err != nil {
				t.Fatal(err)
			}
			planStoreCall(t, d, task.ID, session, "call_get", "fixture_http_get", input)
			if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_get", "fixture_http_get", []byte(input), intent); err != nil {
				t.Fatal(err)
			}
			if err := d.ClaimChatGPTPlanPilotGET(ctx, task.ID, intent, "call_get", strings.Repeat("a", 64)); err != nil {
				t.Fatal(err)
			}
			if c.dispatched {
				if _, err := d.Exec(`UPDATE chatgpt_plan_tool_calls SET dispatched=true WHERE task_id=$1 AND tool_use_id='call_get'`, task.ID); err != nil {
					t.Fatal(err)
				}
			}
			switch c.outcome {
			case "ok":
				if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_get", []byte(`{"content":"body"}`), false); err != nil {
					t.Fatal(err)
				}
			case "error":
				if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_get", []byte(`{"content":"refused"}`), true); err != nil {
					t.Fatal(err)
				}
			case "uncertain":
				if err := d.MarkChatGPTPlanToolCallUncertain(ctx, task.ID, session, "call_get", "the runner did not answer"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := d.Exec(`UPDATE exploration_nodes SET state=$2 WHERE id=$1`, intent, c.intentState); err != nil {
				t.Fatal(err)
			}
			got, err := d.ChatGPTPlanPilotGETDelivered(ctx, task.ID)
			if err != nil || got != c.want {
				t.Fatalf("delivered=%v err=%v, want %v", got, err, c.want)
			}
		})
	}
}

// A workflow completion is stored once. Of many concurrent writers one wins,
// the end reason is workflow_complete, and a later attempt (a replay after a
// restart) changes nothing. A task that ended the ordinary way keeps its empty
// end reason when a workflow completion arrives late.
func TestWorkflowCompleteEndReasonIsStoredOnce(t *testing.T) {
	d, task, _, _, _ := planActionFixture(t)
	read := func(id int64) (status, reason string, completed sql.NullTime) {
		t.Helper()
		if err := d.QueryRow(`SELECT status, end_reason, completed_at FROM tasks WHERE id=$1`, id).Scan(&status, &reason, &completed); err != nil {
			t.Fatal(err)
		}
		return
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			won, err := d.SetTerminalStatusGuarded(task.ID, "done", EndReasonWorkflowComplete)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if won {
				wins++
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d writers recorded the completion", wins)
	}
	status, reason, first := read(task.ID)
	if status != "done" || reason != EndReasonWorkflowComplete || !first.Valid {
		t.Fatalf("status=%q end_reason=%q completed=%v", status, reason, first)
	}
	// Replay: the same completion again, and a different terminal status.
	for _, attempt := range [][2]string{{"done", EndReasonWorkflowComplete}, {"done", ""}, {"timeout", EndReasonBudget}} {
		if won, err := d.SetTerminalStatusGuarded(task.ID, attempt[0], attempt[1]); err != nil || won {
			t.Fatalf("replay %v: won=%v err=%v", attempt, won, err)
		}
	}
	status, reason, again := read(task.ID)
	if status != "done" || reason != EndReasonWorkflowComplete || !again.Time.Equal(first.Time) {
		t.Fatalf("a replay changed the record: status=%q end_reason=%q completed=%v (was %v)", status, reason, again.Time, first.Time)
	}
	got, err := d.GetTask(task.ID)
	if err != nil || got == nil || got.EndReason != EndReasonWorkflowComplete || got.Status != "done" {
		t.Fatalf("reloaded task: %+v %v", got, err)
	}
	// The task runs again: the reason belongs to the finished run only.
	if err := d.SetStatus(task.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if _, reason, _ := read(task.ID); reason != "" {
		t.Fatalf("a running task kept end_reason %q", reason)
	}
	// An ordinary completion is not turned into a workflow one afterwards.
	if won, err := d.SetTerminalStatusGuarded(task.ID, "done", ""); err != nil || !won {
		t.Fatalf("ordinary completion: won=%v err=%v", won, err)
	}
	if won, err := d.SetTerminalStatusGuarded(task.ID, "done", EndReasonWorkflowComplete); err != nil || won {
		t.Fatalf("late workflow completion: won=%v err=%v", won, err)
	}
	if status, reason, _ := read(task.ID); status != "done" || reason != "" {
		t.Fatalf("ordinary completion overwritten: status=%q end_reason=%q", status, reason)
	}
}
