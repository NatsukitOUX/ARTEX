package db

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// Many concurrent live reservations, from separate connections as separate
// panel processes would make them, never pass a daily limit together; a
// refused reservation records nothing; the ledger keeps what the task's own
// rows lose when the task is deleted.
func TestPlanDailyLimitsAreAtomicAndTheLedgerIsDurable(t *testing.T) {
	d, task, _, _, _ := planActionFixture(t)
	ctx := t.Context()
	var account int64
	if err := d.QueryRow(`SELECT account_id FROM chatgpt_plan_task_identity WHERE task_id=$1`, task.ID).Scan(&account); err != nil {
		t.Fatal(err)
	}
	// A second handle on the same database: another panel process.
	dsn, _, err := DSN()
	if err != nil {
		t.Fatal(err)
	}
	other, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	reserve := func(h *DB, limits ChatGPTPlanRequestLimits) (int64, error) {
		id, _, err := h.ReserveChatGPTPlanModelRequestWith(ctx, ChatGPTPlanReservation{TaskID: task.ID, Session: "s", Instance: uuid.New(), Route: ChatGPTPlanRouteLive, Limits: limits})
		return id, err
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ids []int64
	refused := 0
	for i := 0; i < 24; i++ {
		h := d
		if i%2 == 1 {
			h = other
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := reserve(h, ChatGPTPlanRequestLimits{AccountPerDay: 4})
			mu.Lock()
			defer mu.Unlock()
			var limit *ChatGPTPlanLimitError
			switch {
			case err == nil:
				ids = append(ids, id)
			case errors.As(err, &limit) && limit.Scope == "account_day" && limit.Limit == 4:
				refused++
			default:
				t.Errorf("reservation: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(ids) != 4 || refused != 20 {
		t.Fatalf("%d reserved, %d refused; want 4 and 20", len(ids), refused)
	}
	acc, system, err := d.ChatGPTPlanLiveUsageToday(ctx, account)
	if err != nil || acc != 4 || system < 4 {
		t.Fatalf("today: account=%d system=%d %v", acc, system, err)
	}
	// The system limit counts every account.
	if _, err := reserve(d, ChatGPTPlanRequestLimits{SystemPerDay: system}); err == nil || !strings.Contains(err.Error(), "this ARTEX installation") {
		t.Fatalf("at the system limit: %v", err)
	}
	// A mock-route request is recorded and is under no daily limit.
	if _, _, err := d.ReserveChatGPTPlanModelRequestWith(ctx, ChatGPTPlanReservation{TaskID: task.ID, Session: "s", Instance: uuid.New(), Limits: ChatGPTPlanRequestLimits{AccountPerDay: 1, SystemPerDay: 1}}); err != nil {
		t.Fatalf("mock-route reservation: %v", err)
	}
	// Bad reservations.
	for name, r := range map[string]ChatGPTPlanReservation{
		"route":   {TaskID: task.ID, Instance: uuid.New(), Route: "elsewhere"},
		"attempt": {TaskID: task.ID, Instance: uuid.New(), Attempt: 17},
		"limit":   {TaskID: task.ID, Instance: uuid.New(), Route: ChatGPTPlanRouteLive, Limits: ChatGPTPlanRequestLimits{AccountPerDay: -1}},
	} {
		if _, _, err := d.ReserveChatGPTPlanModelRequestWith(ctx, r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// Finishing writes the request row and the ledger row together, once,
	// with a fixed label.
	if err := d.FinishChatGPTPlanModelRequestAs(ctx, ids[0], "", 100, 20); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChatGPTPlanModelRequestAs(ctx, ids[1], "quota_exhausted", 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChatGPTPlanModelRequestAs(ctx, ids[2], "Upstream said: sk-secret!", 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChatGPTPlanModelRequestAs(ctx, ids[0], "", 1, 1); err == nil {
		t.Fatal("a request was finished twice")
	}
	var states string
	if err := d.QueryRow(`SELECT string_agg(state||':'||failure_kind||':'||input_tokens, ',' ORDER BY id) FROM chatgpt_plan_usage_ledger WHERE task_id=$1 AND route='live'`, task.ID).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if states != "completed::100,failed:quota_exhausted:0,failed:unclassified:0,sent::0" {
		t.Fatalf("ledger: %s", states)
	}
	// The ledger cannot be edited or emptied.
	if _, err := d.Exec(`UPDATE chatgpt_plan_usage_ledger SET input_tokens=1 WHERE request_id=$1`, ids[0]); err == nil {
		t.Fatal("a finished ledger row was changed")
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_usage_ledger SET usage_day=usage_day-1 WHERE request_id=$1`, ids[3]); err == nil {
		t.Fatal("an open ledger row's day was changed")
	}
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_usage_ledger WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("ledger rows were deleted")
	}

	// The owner reads the ledger; another user reads none of it.
	view, err := d.ChatGPTPlanUsage(ctx, "ARTEX", 1)
	if err != nil {
		t.Fatal(err)
	}
	var live *ChatGPTPlanUsageTask
	for n := range view.Tasks {
		if view.Tasks[n].TaskID == task.ID && view.Tasks[n].Route == "live" {
			live = &view.Tasks[n]
		}
	}
	if live == nil || live.Requests != 4 || live.Failed != 2 || live.InputTokens != 100 || strings.Join(live.FailureKinds, ",") != "quota_exhausted,unclassified" || view.Today.Accounts[account] != 4 {
		t.Fatalf("owner's view: %+v today=%+v", live, view.Today)
	}
	if theirs, err := d.ChatGPTPlanUsage(ctx, "someone-else", 366); err != nil || len(theirs.Tasks) != 0 || len(theirs.Days) != 0 || len(theirs.Today.Accounts) != 0 {
		t.Fatalf("another user's view: %+v %v", theirs, err)
	}
	for _, bad := range []int{0, 367} {
		if _, err := d.ChatGPTPlanUsage(ctx, "ARTEX", bad); err == nil {
			t.Errorf("%d days accepted", bad)
		}
	}

	// Deleting the task removes its request rows and leaves the ledger, so
	// the day's count does not go down.
	if err := d.DeleteTask(task.ID); err != nil {
		t.Fatal(err)
	}
	var requests, ledger int
	if err := d.QueryRow(`SELECT (SELECT count(*) FROM chatgpt_plan_model_requests WHERE task_id=$1), (SELECT count(*) FROM chatgpt_plan_usage_ledger WHERE task_id=$1)`, task.ID).Scan(&requests, &ledger); err != nil {
		t.Fatal(err)
	}
	if ledger != 5 {
		t.Fatalf("after the task was deleted: %d request rows, %d ledger rows; want the 5 ledger rows kept", requests, ledger)
	}
	if acc, _, _ := d.ChatGPTPlanLiveUsageToday(ctx, account); acc != 4 {
		t.Fatalf("deleting the task changed today's count to %d", acc)
	}
}

// A stored response shape holds labels, counts and sizes. Whatever a caller
// passes as a label or an event type, response text does not get in.
func TestPlanResponseShapeStoresNoContent(t *testing.T) {
	d, task, _, _, _ := planActionFixture(t)
	ctx := t.Context()
	var account int64
	if err := d.QueryRow(`SELECT account_id FROM chatgpt_plan_task_identity WHERE task_id=$1`, task.ID).Scan(&account); err != nil {
		t.Fatal(err)
	}
	const secret = "Bearer sk-live-secret and the user's words"
	if err := d.RecordChatGPTPlanResponseShape(ctx, ChatGPTPlanResponseShape{TaskID: task.ID, AccountID: account, Model: "m", HTTPStatus: 200, Outcome: "completed",
		Label: secret, EventCount: 3, TotalBytes: 900, Events: []ChatGPTPlanShapeEvent{
			{Type: "response.created", Count: 1, Bytes: 100}, {Type: secret, Count: 1, Bytes: 700}, {Type: "response.completed", Count: 1, Bytes: 100}, {Type: "x", Count: -1}}}); err != nil {
		t.Fatal(err)
	}
	many := make([]ChatGPTPlanShapeEvent, 2000)
	for n := range many {
		many[n] = ChatGPTPlanShapeEvent{Type: "response.output_text.delta", Count: 1, Bytes: 10}
	}
	if err := d.RecordChatGPTPlanResponseShape(ctx, ChatGPTPlanResponseShape{TaskID: task.ID, AccountID: account, Model: "m", HTTPStatus: 503, Outcome: "failed", Label: "temporarily_unavailable", EventCount: 2000, Events: many}); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]ChatGPTPlanResponseShape{
		"outcome": {TaskID: task.ID, AccountID: account, Outcome: "fine"},
		"task":    {AccountID: account, Outcome: "completed"},
		"status":  {TaskID: task.ID, AccountID: account, Outcome: "completed", HTTPStatus: 1000},
	} {
		if err := d.RecordChatGPTPlanResponseShape(ctx, s); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	shapes, err := d.ChatGPTPlanResponseShapes(ctx, task.ID)
	if err != nil || len(shapes) != 2 {
		t.Fatalf("%d shapes %v", len(shapes), err)
	}
	if shapes[0].Label != "unlabelled" || len(shapes[0].Events) != 3 || shapes[0].Events[1].Type != "other" || shapes[0].Events[1].Bytes != 700 {
		t.Fatalf("first shape: %+v", shapes[0])
	}
	if len(shapes[1].Events) != maxPlanShapeRuns || shapes[1].EventCount != 2000 || shapes[1].HTTPStatus != 503 {
		t.Fatalf("second shape: %d runs, %+v", len(shapes[1].Events), shapes[1].EventCount)
	}
	var dump string
	if err := d.QueryRow(`SELECT string_agg(row_to_json(s)::text, ' ') FROM chatgpt_plan_response_shapes s WHERE task_id=$1`, task.ID).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dump, "sk-live") || strings.Contains(dump, "words") || strings.Contains(dump, "Bearer") {
		t.Fatalf("the table holds what was passed as a label: %s", dump)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_response_shapes SET label='x' WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("a stored shape was changed")
	}
}

// The admission lock of one account serializes its holders and leaves other
// accounts alone.
func TestPlanAccountAdmissionLock(t *testing.T) {
	d, _, _, _, _ := planActionFixture(t)
	ctx := t.Context()
	release, err := d.AcquireChatGPTPlanAccountAdmission(ctx, 987654)
	if err != nil {
		t.Fatal(err)
	}
	otherAccount, err := d.AcquireChatGPTPlanAccountAdmission(ctx, 987655)
	if err != nil {
		t.Fatal(err)
	}
	otherAccount()
	got := make(chan struct{})
	go func() {
		r, err := d.AcquireChatGPTPlanAccountAdmission(ctx, 987654)
		if err == nil {
			r()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("two holders of one account's admission lock")
	default:
	}
	release()
	release() // releasing twice is harmless
	<-got
	if _, err := d.AcquireChatGPTPlanAccountAdmission(ctx, 0); err == nil {
		t.Fatal("account 0 accepted")
	}
}
