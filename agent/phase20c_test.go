package agent

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// "No goal is open" is not "the goals are met". A task without a goal, or
// whose goals were abandoned, is over without having verified anything; only
// a task whose every goal is met is a verified completion.
func TestVerifiedOutcomeNeedsEveryGoalMet(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTask("Phase 20C zero-goal fixture", "", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	s := d.Exploration(task.ExplorationID)
	setState := func(id int64, state string) {
		t.Helper()
		if _, err := d.Exec(`UPDATE exploration_nodes SET state=$2 WHERE id=$1 AND kind='goal'`, id, state); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, want PlanOutcome, wantErr bool, inReason string) {
		t.Helper()
		outcome, reason, err := verifiedOutcome(t.Context(), s, true, "the model says all goals are met", nil)
		if outcome != want || (err != nil) != wantErr || !strings.Contains(reason, inReason) {
			t.Fatalf("%s: outcome=%q reason=%q err=%v; want %q", when, outcome, reason, err, want)
		}
	}
	if total, open, met, err := s.GoalCounts(); err != nil || total != 0 || open != 0 || met != 0 {
		t.Fatalf("goal counts of a new task: %d %d %d %v", total, open, met, err)
	}
	check("no goal", PlanWorkflowComplete, false, "has no goal")
	if NoGoalCompletionReason == "" || strings.Contains(strings.ToLower(NoGoalCompletionReason), "goal met") {
		t.Fatal("the no-goal reason reads as a met goal")
	}
	g1, err := s.AddGoal(map[string]any{"text": "first"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	check("one open goal", PlanContinue, true, "")
	setState(g1, "abandoned")
	check("one abandoned goal", PlanWorkflowComplete, false, "0 of 1 goals were met")
	g2, err := s.AddGoal(map[string]any{"text": "second"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	setState(g2, "met")
	check("one met, one abandoned", PlanWorkflowComplete, false, "1 of 2 goals were met")
	setState(g1, "met")
	check("every goal met", PlanGoalsVerified, false, "the model says")
	// A round that did not report the goals met concludes nothing.
	if outcome, _, err := verifiedOutcome(t.Context(), s, false, "", nil); outcome != PlanContinue || err != nil {
		t.Fatalf("an unfinished round: %q %v", outcome, err)
	}
}

type scriptedProvider struct {
	asked int
	// fail returns the error of request n (1-based), or nil.
	fail func(n int) error
}

func (p *scriptedProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.asked++
	if p.fail != nil {
		if err := p.fail(p.asked); err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "done"}}}, "end_turn", llm.Usage{InputTokens: 3, OutputTokens: 2}, nil
}

func (p *scriptedProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { yield(llm.StreamEvent{}, errors.New("not used")) }
}

var errTemporary = errors.New("temporary")

type ledgerLine struct {
	Route, State, Kind string
	Attempt            int
}

func ledgerOf(t *testing.T, d *db.DB, taskID int64) []ledgerLine {
	t.Helper()
	rows, err := d.Query(`SELECT route,state,failure_kind,attempt FROM chatgpt_plan_usage_ledger WHERE task_id=$1 ORDER BY id`, taskID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []ledgerLine
	for rows.Next() {
		var l ledgerLine
		if err := rows.Scan(&l.Route, &l.State, &l.Kind, &l.Attempt); err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	return out
}

// A live request is counted against the daily limits before it is sent; a
// request a limit refuses is not sent, not recorded, and holds the task. A
// mock-route request is in the ledger and under no daily limit.
func TestMeteredDailyLimitsRefuseBeforeSending(t *testing.T) {
	f := newContinuationFixture(t)
	model := &scriptedProvider{}
	c, ctx := f.process(t, false)
	c.Route, c.Limits = db.ChatGPTPlanRouteLive, db.ChatGPTPlanRequestLimits{AccountPerDay: 2}
	c.FailureKind = func(error) string { return "temporarily_unavailable" }
	p := c.Provider(model)
	for n := 1; n <= 2; n++ {
		if _, _, _, err := p.Complete(ctx, llm.CompletionRequest{}); err != nil {
			t.Fatalf("request %d: %v", n, err)
		}
	}
	_, _, _, err := p.Complete(ctx, llm.CompletionRequest{})
	if !errors.Is(err, ErrContinuationBudget) || !strings.Contains(err.Error(), "this ChatGPT account has used its daily live model request limit (2 of 2") {
		t.Fatalf("third request: %v", err)
	}
	if model.asked != 2 || len(f.blocks) != 1 {
		t.Fatalf("model asked %d times, %d holds; want 2 and 1", model.asked, len(f.blocks))
	}
	if rows := ledgerOf(t, f.d, f.task.ID); len(rows) != 2 || rows[0] != (ledgerLine{"live", "completed", "", 1}) {
		t.Fatalf("ledger: %+v", rows)
	}
	if usage, _ := f.d.ChatGPTPlanModelUsageOf(t.Context(), f.task.ID); usage.Requests != 2 || usage.InputTokens != 6 {
		t.Fatalf("task usage: %+v", usage)
	}
	// The system limit, relative to whatever this database already holds today.
	_, system, err := f.d.ChatGPTPlanLiveUsageToday(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	c.Limits = db.ChatGPTPlanRequestLimits{SystemPerDay: system}
	if _, _, _, err := p.Complete(ctx, llm.CompletionRequest{}); !errors.Is(err, ErrContinuationBudget) || !strings.Contains(err.Error(), "this ARTEX installation") {
		t.Fatalf("at the system limit: %v", err)
	}
	// The mock route is recorded and not limited by the day.
	c.Route = ""
	if _, _, _, err := p.Complete(ctx, llm.CompletionRequest{}); err != nil {
		t.Fatalf("mock-route request under exhausted live limits: %v", err)
	}
	if rows := ledgerOf(t, f.d, f.task.ID); len(rows) != 3 || rows[2].Route != "mock" {
		t.Fatalf("ledger: %+v", rows)
	}
	if model.asked != 3 {
		t.Fatalf("model asked %d times", model.asked)
	}
}

// The bounded backoff is off unless a caller asks for it. On, each retry is
// reserved, counted and recorded like any request; it stops at its bound, at
// the task's budget, at a daily limit, on an error that is not temporary, and
// when the work is cancelled.
func TestMeteredTemporaryRetryIsOptInAndBounded(t *testing.T) {
	always := func(int) error { return errTemporary }
	retryable := func(err error) bool { return errors.Is(err, errTemporary) }
	kind := func(err error) string {
		if errors.Is(err, errTemporary) {
			return "temporarily_unavailable"
		}
		return "upstream_error"
	}
	cases := []struct {
		name    string
		retries int
		budget  int
		limits  db.ChatGPTPlanRequestLimits
		fail    func(int) error
		asked   int
		ok      bool
		holds   int
	}{
		{"off by default", 0, 10, db.ChatGPTPlanRequestLimits{}, always, 1, false, 1},
		{"recovers within the bound", 3, 10, db.ChatGPTPlanRequestLimits{}, func(n int) error {
			if n <= 2 {
				return errTemporary
			}
			return nil
		}, 3, true, 0},
		{"stops at the bound", 2, 10, db.ChatGPTPlanRequestLimits{}, always, 3, false, 1},
		{"stops at the task budget", 5, 2, db.ChatGPTPlanRequestLimits{}, always, 2, false, 1},
		{"stops at the daily limit", 5, 10, db.ChatGPTPlanRequestLimits{AccountPerDay: 2}, always, 2, false, 1},
		{"another error is not retried", 5, 10, db.ChatGPTPlanRequestLimits{}, func(int) error { return errors.New("refused") }, 1, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newContinuationFixture(t)
			if err := f.d.SetChatGPTPlanModelBudget(t.Context(), f.task.ID, tc.budget, "ARTEX"); err != nil {
				t.Fatal(err)
			}
			model := &scriptedProvider{fail: tc.fail}
			c, ctx := f.process(t, false)
			c.Route, c.Limits, c.FailureKind = db.ChatGPTPlanRouteLive, tc.limits, kind
			c.HoldOnModelError = true
			c.TemporaryRetries, c.Retryable = tc.retries, retryable
			var waits []int
			c.RetryDelay = func(n int) time.Duration { waits = append(waits, n); return time.Millisecond }
			_, _, _, err := c.Provider(model).Complete(ctx, llm.CompletionRequest{})
			if (err == nil) != tc.ok || model.asked != tc.asked || len(f.blocks) != tc.holds {
				t.Fatalf("err=%v asked=%d holds=%d; want ok=%v asked=%d holds=%d", err, model.asked, len(f.blocks), tc.ok, tc.asked, tc.holds)
			}
			rows := ledgerOf(t, f.d, f.task.ID)
			if len(rows) != tc.asked {
				t.Fatalf("%d ledger rows for %d requests: %+v", len(rows), tc.asked, rows)
			}
			for n, r := range rows {
				if r.Attempt != n+1 || r.Route != "live" {
					t.Fatalf("ledger row %d: %+v", n, r)
				}
			}
			if usage, _ := f.d.ChatGPTPlanModelUsageOf(t.Context(), f.task.ID); usage.Requests != tc.asked {
				t.Fatalf("task usage %+v for %d requests", usage, tc.asked)
			}
			if len(waits) > tc.retries {
				t.Fatalf("%d waits with a bound of %d", len(waits), tc.retries)
			}
		})
	}
	// Cancelled during the wait: nothing more is sent.
	f := newContinuationFixture(t)
	model := &scriptedProvider{fail: always}
	c, base := f.process(t, false)
	ctx, cancel := context.WithCancel(base)
	c.Route, c.TemporaryRetries, c.Retryable = db.ChatGPTPlanRouteLive, 5, retryable
	c.RetryDelay = func(int) time.Duration { cancel(); return time.Hour }
	began := time.Now()
	if _, _, _, err := c.Provider(model).Complete(ctx, llm.CompletionRequest{}); err == nil || model.asked != 1 || time.Since(began) > 5*time.Second {
		t.Fatalf("cancelled wait: err=%v asked=%d after %s", err, model.asked, time.Since(began))
	}
}
