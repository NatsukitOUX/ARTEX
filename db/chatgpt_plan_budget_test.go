package db

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestPlanModelRequestBudgetIsAHardLimit(t *testing.T) {
	d, task, _, _, _ := planActionFixture(t)
	ctx := t.Context()
	instance := uuid.New()

	// A guarded task without a budget row has the default, not none.
	if u, err := d.ChatGPTPlanModelUsageOf(ctx, task.ID); err != nil || u.Limit != DefaultChatGPTPlanModelRequests || u.Requests != 0 || u.Exhausted {
		t.Fatalf("default budget: %+v %v", u, err)
	}
	for _, bad := range []int{0, -1, 100001} {
		if err := d.SetChatGPTPlanModelBudget(ctx, task.ID, bad, "ARTEX"); err == nil {
			t.Fatalf("budget %d accepted", bad)
		}
	}
	if err := d.SetChatGPTPlanModelBudget(ctx, task.ID, 5, "ARTEX"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetChatGPTPlanModelBudget(ctx, task.ID, 500, "ARTEX"); err == nil {
		t.Fatal("the budget was set twice")
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_model_budgets SET max_requests=500 WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("the budget row was changed")
	}

	// Twenty concurrent conversations, five requests allowed.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ids []int64
	refused := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, _, err := d.ReserveChatGPTPlanModelRequest(ctx, task.ID, "session", instance)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ids = append(ids, id)
			case errors.Is(err, ErrChatGPTPlanBudgetExhausted):
				refused++
			default:
				t.Errorf("reserve: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(ids) != 5 || refused != 15 {
		t.Fatalf("reserved %d, refused %d", len(ids), refused)
	}
	if n := planCount(t, d, `SELECT count(*) FROM chatgpt_plan_model_requests WHERE task_id=$1`, task.ID); n != 5 {
		t.Fatalf("refused requests were recorded: %d rows", n)
	}

	// Outcomes: recorded once; a failed or unfinished request still counts.
	if err := d.FinishChatGPTPlanModelRequest(ctx, ids[0], false, 120, 30); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChatGPTPlanModelRequest(ctx, ids[1], true, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChatGPTPlanModelRequest(ctx, ids[0], false, 1, 1); err == nil {
		t.Fatal("a finished request was finished again")
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_model_requests SET input_tokens=0 WHERE id=$1`, ids[0]); err == nil {
		t.Fatal("a finished request was changed")
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_model_requests SET task_id=task_id WHERE id=$1 AND false`, ids[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_model_requests WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("request records were deleted while the task exists")
	}
	u, err := d.ChatGPTPlanModelUsageOf(ctx, task.ID)
	if err != nil || u.Requests != 5 || u.Limit != 5 || u.Failed != 1 || u.Unfinished != 3 || u.InputTokens != 120 || u.OutputTokens != 30 || !u.Exhausted {
		t.Fatalf("usage: %+v %v", u, err)
	}

	// Extension: the owner, with current consent, explicitly.
	refusedExt := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: extended", name)
		}
	}
	_, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "ARTEX", 1, false, 10, "why")
	refusedExt("no consent", err)
	_, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "ARTEX", 1, true, 0, "why")
	refusedExt("zero", err)
	_, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "ARTEX", 1, true, 1001, "why")
	refusedExt("too many", err)
	_, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "ARTEX", 1, true, 10, "  ")
	refusedExt("no justification", err)
	_, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "mallory", 1, true, 10, "why")
	if !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("another actor: %v", err)
	}
	_, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "ARTEX", 2, true, 10, "why")
	refusedExt("another login session", err)
	if n := planCount(t, d, `SELECT count(*) FROM chatgpt_plan_model_budget_extensions WHERE task_id=$1`, task.ID); n != 0 {
		t.Fatalf("refused extensions were recorded: %d", n)
	}
	u, err = d.ExtendChatGPTPlanModelBudget(ctx, task.ID, "ARTEX", 1, true, 2, "two more to finish the report")
	if err != nil || u.Limit != 7 || u.Requests != 5 || u.Exhausted || u.Extensions != 1 {
		t.Fatalf("extension: %+v %v", u, err)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_model_budget_extensions SET added_requests=1000 WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("an extension was changed")
	}
	for i := 0; i < 2; i++ {
		if _, _, err := d.ReserveChatGPTPlanModelRequest(ctx, task.ID, "session", instance); err != nil {
			t.Fatalf("request %d after the extension: %v", i, err)
		}
	}
	if _, u, err := d.ReserveChatGPTPlanModelRequest(ctx, task.ID, "session", instance); !errors.Is(err, ErrChatGPTPlanBudgetExhausted) || u.Requests != 7 || u.Limit != 7 {
		t.Fatalf("after the extension was used: %+v %v", u, err)
	}

	// An ordinary task has no guarded budget and cannot reserve.
	if _, _, err := d.ReserveChatGPTPlanModelRequest(ctx, task.ID+100000, "session", instance); err == nil || errors.Is(err, ErrChatGPTPlanBudgetExhausted) {
		t.Fatalf("unguarded task: %v", err)
	}
}
