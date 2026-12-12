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

// Panel processes that share a database can be started with different daily
// limits. The database keeps the lowest one declared, and a reservation is
// held to it whatever the reserving panel was started with.
func TestPlanDailyCeilingBindsPanelsWithConflictingLimits(t *testing.T) {
	d, task, _, _, _ := planActionFixture(t)
	ctx := t.Context()
	var account int64
	if err := d.QueryRow(`SELECT account_id FROM chatgpt_plan_task_identity WHERE task_id=$1`, task.ID).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if err := d.SetChatGPTPlanModelBudget(ctx, task.ID, 1000, "ARTEX"); err != nil {
		t.Fatal(err)
	}
	// Other tests of this package's database leave no ceiling behind, and
	// this one takes its own away again: the table is test-owned here.
	clear := func() {
		if _, err := d.Exec(`ALTER TABLE chatgpt_plan_usage_ceiling DISABLE TRIGGER plan_usage_ceiling_guard; DELETE FROM chatgpt_plan_usage_ceiling; ALTER TABLE chatgpt_plan_usage_ceiling ENABLE TRIGGER plan_usage_ceiling_guard`); err != nil {
			t.Fatal(err)
		}
	}
	clear()
	t.Cleanup(clear)
	lim := func(a, s int) ChatGPTPlanRequestLimits {
		return ChatGPTPlanRequestLimits{AccountPerDay: a, SystemPerDay: s}
	}
	declare := func(l ChatGPTPlanRequestLimits, raise bool) ChatGPTPlanRequestLimits {
		t.Helper()
		got, err := d.DeclareChatGPTPlanLimits(ctx, l, uuid.New(), raise)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	const far = 100000

	// No ceiling yet: a panel's own limits are all there is.
	if got, err := d.ChatGPTPlanEffectiveLimits(ctx, lim(7, far)); err != nil || got != lim(7, far) {
		t.Fatalf("without a ceiling: %+v %v", got, err)
	}
	// Panel A declares 6; panel B, started with 500, does not lift it; panel
	// C, started with 4, lowers it; the system limit moves on its own.
	if got := declare(lim(6, far), false); got != lim(6, far) {
		t.Fatalf("first declaration: %+v", got)
	}
	if got := declare(lim(500, far), false); got != lim(6, far) {
		t.Fatalf("a higher declaration changed the ceiling: %+v", got)
	}
	if got := declare(lim(4, far), false); got != lim(4, far) {
		t.Fatalf("a lower declaration: %+v", got)
	}
	if got := declare(lim(9, far-1), false); got != lim(4, far-1) {
		t.Fatalf("mixed declaration: %+v", got)
	}
	for _, bad := range []ChatGPTPlanRequestLimits{lim(0, 5), lim(5, 0), lim(-1, 5), lim(100001, 5)} {
		if _, err := d.DeclareChatGPTPlanLimits(ctx, bad, uuid.New(), true); err == nil {
			t.Errorf("declared %+v", bad)
		}
	}
	// What each panel is held to: the lower of its own number and the ceiling.
	for _, c := range []struct{ configured, want ChatGPTPlanRequestLimits }{
		{lim(500, far), lim(4, far-1)}, {lim(3, 50), lim(3, 50)}, {lim(0, 0), lim(4, far-1)},
	} {
		if got, err := d.ChatGPTPlanEffectiveLimits(ctx, c.configured); err != nil || got != c.want {
			t.Fatalf("configured %+v: held to %+v, want %+v (%v)", c.configured, got, c.want, err)
		}
	}

	// Two panels reserve at once, one configured with 500 and one with no
	// number of its own. Together they get the ceiling's 4 and no more.
	dsn, _, err := DSN()
	if err != nil {
		t.Fatal(err)
	}
	other, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted, refused := 0, 0
	for i := 0; i < 30; i++ {
		h, configured := d, lim(500, far)
		if i%2 == 1 {
			h, configured = other, lim(0, 0)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := h.ReserveChatGPTPlanModelRequestWith(ctx, ChatGPTPlanReservation{TaskID: task.ID, Session: "s", Instance: uuid.New(), Route: ChatGPTPlanRouteLive, Limits: configured})
			mu.Lock()
			defer mu.Unlock()
			var limit *ChatGPTPlanLimitError
			switch {
			case err == nil:
				granted++
			case errors.As(err, &limit) && limit.Scope == "account_day" && limit.Limit == 4:
				refused++
			default:
				t.Errorf("reservation: %v", err)
			}
		}()
	}
	wg.Wait()
	if granted != 4 || refused != 26 {
		t.Fatalf("%d granted, %d refused; the ceiling is 4", granted, refused)
	}

	// The ceiling goes up only deliberately, and the database refuses a
	// raise or a delete that does not say so.
	if _, err := d.Exec(`UPDATE chatgpt_plan_usage_ceiling SET account_per_day=1000`); err == nil {
		t.Fatal("the ceiling was raised by a plain update")
	}
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_usage_ceiling`); err == nil {
		t.Fatal("the ceiling was deleted")
	}
	if got := declare(lim(6, far), true); got != lim(6, far) {
		t.Fatalf("deliberate raise: %+v", got)
	}
	if _, _, err := d.ReserveChatGPTPlanModelRequestWith(ctx, ChatGPTPlanReservation{TaskID: task.ID, Session: "s", Instance: uuid.New(), Route: ChatGPTPlanRouteLive, Limits: lim(500, far)}); err != nil {
		t.Fatalf("after the raise: %v", err)
	}
	// A raise is exact: it can also set a lower number.
	if got := declare(lim(2, 9), true); got != lim(2, 9) {
		t.Fatalf("raise to lower numbers: %+v", got)
	}
	// Ten panels raise at once, each with its own target, all written for
	// the stored 2/9. One raise happens; the others find the ceiling changed
	// and raise nothing.
	var raises sync.WaitGroup
	var won, stale int
	for i := 0; i < 10; i++ {
		h, target := d, lim(100+i, 1000+i)
		if i%2 == 1 {
			h = other
		}
		raises.Add(1)
		go func() {
			defer raises.Done()
			from := lim(2, 9)
			got, err := h.DeclareChatGPTPlanLimitsFrom(ctx, target, uuid.New(), true, &from)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && got == target:
				won++
			case errors.Is(err, ErrChatGPTPlanCeilingRaiseStale) && got.AccountPerDay >= 100:
				stale++
			default:
				t.Errorf("concurrent raise to %+v: %+v %v", target, got, err)
			}
		}()
	}
	raises.Wait()
	winner, err := d.ChatGPTPlanEffectiveLimits(ctx, lim(0, 0))
	if err != nil || won != 1 || stale != 9 || winner.AccountPerDay < 100 || winner.SystemPerDay != winner.AccountPerDay+900 {
		t.Fatalf("%d raised, %d refused, ceiling %+v (%v)", won, stale, winner, err)
	}
	// The same raise again is nothing to do; one written for other limits
	// is refused and lowers nothing it was not asked to.
	from := lim(2, 9)
	if got, err := d.DeclareChatGPTPlanLimitsFrom(ctx, winner, uuid.New(), true, &from); err != nil || got != winner {
		t.Fatalf("repeating the raise that happened: %+v %v", got, err)
	}
	if got, err := d.DeclareChatGPTPlanLimitsFrom(ctx, lim(90000, 90000), uuid.New(), true, &from); !errors.Is(err, ErrChatGPTPlanCeilingRaiseStale) || got != winner {
		t.Fatalf("a raise written for limits that are gone: %+v %v", got, err)
	}
	if got := declare(lim(2, 9), true); got != lim(2, 9) {
		t.Fatalf("back to 2/9: %+v", got)
	}
	changes, err := d.ChatGPTPlanCeilingHistory(ctx, 2)
	if err != nil || len(changes) != 2 || changes[0].Action != "raised" || changes[0].AccountPerDay != 2 || changes[0].PreviousAccount == nil || *changes[0].PreviousAccount != winner.AccountPerDay || changes[1].AccountPerDay != winner.AccountPerDay {
		t.Fatalf("history read back: %+v %v", changes, err)
	}
	var history string
	if err := d.QueryRow(`SELECT string_agg(action||':'||account_per_day||'/'||system_per_day, ',' ORDER BY id) FROM (SELECT * FROM chatgpt_plan_usage_ceiling_history ORDER BY id LIMIT 5) h`).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if history != "declared:6/100000,lowered:4/100000,lowered:4/99999,raised:6/100000,raised:2/9" {
		t.Fatalf("history: %s", history)
	}
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_usage_ceiling_history`); err == nil {
		t.Fatal("the ceiling history was deleted")
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_usage_ceiling_history SET action='declared'`); err == nil {
		t.Fatal("the ceiling history was changed")
	}
}
