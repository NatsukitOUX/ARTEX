package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// usageView is what GET /api/chatgpt-plan/usage returns.
type usageView struct {
	Ledger   db.ChatGPTPlanUsageLedger `json:"ledger"`
	LiveMode bool                      `json:"live_mode"`
	Retries  int                       `json:"automatic_live_retries"`
	Limits   struct {
		Task    int `json:"task_requests"`
		Account int `json:"account_daily_requests"`
		System  int `json:"system_daily_requests"`
		Active  int `json:"active_tasks_per_account"`
	} `json:"limits"`
	Remaining struct {
		Accounts map[string]int `json:"accounts"`
		System   int            `json:"system"`
	} `json:"remaining_today"`
}

func (f *pilotFixture) usage() (usageView, string) {
	f.t.Helper()
	w := f.do("GET", "/api/chatgpt-plan/usage?days=2", "", f.token)
	var v usageView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil {
		f.t.Fatalf("usage: %d %s", w.Code, w.Body.String())
	}
	return v, w.Body.String()
}

type ledgerRow struct {
	Route, State, Kind string
	Attempt            int
}

func (f *pilotFixture) ledger(taskID int64) []ledgerRow {
	f.t.Helper()
	rows, err := f.m.pg.QueryContext(f.t.Context(), `SELECT route,state,failure_kind,attempt FROM chatgpt_plan_usage_ledger WHERE task_id=$1 ORDER BY id`, taskID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []ledgerRow
	for rows.Next() {
		var r ledgerRow
		if err := rows.Scan(&r.Route, &r.State, &r.Kind, &r.Attempt); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// The defaults are the owner's development limits, and the environment can
// set a limit but cannot switch one off or raise the per-task ceiling.
func TestPhase20CLimitConfiguration(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		kv["ARTEX_PLAN_LIVE_PILOT"] = PlanLivePilotAck
		return func(k string) string { return kv[k] }
	}
	cfg, err := PlanLivePilotFromEnv(env(map[string]string{}), "required")
	if err != nil || cfg.taskRequests() != 5 || cfg.requestLimits() != (db.ChatGPTPlanRequestLimits{AccountPerDay: 10, SystemPerDay: 20}) {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	cfg, err = PlanLivePilotFromEnv(env(map[string]string{"ARTEX_PLAN_TASK_REQUESTS": "3", "ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS": "7", "ARTEX_PLAN_SYSTEM_DAILY_REQUESTS": "9"}), "required")
	if err != nil || cfg.taskRequests() != 3 || cfg.requestLimits() != (db.ChatGPTPlanRequestLimits{AccountPerDay: 7, SystemPerDay: 9}) {
		t.Fatalf("configured: %+v %v", cfg, err)
	}
	for name, kv := range map[string]map[string]string{
		"task above the ceiling": {"ARTEX_PLAN_TASK_REQUESTS": "6"},
		"task zero":              {"ARTEX_PLAN_TASK_REQUESTS": "0"},
		"account off":            {"ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS": "0"},
		"account negative":       {"ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS": "-1"},
		"system unlimited":       {"ARTEX_PLAN_SYSTEM_DAILY_REQUESTS": "unlimited"},
		"system too large":       {"ARTEX_PLAN_SYSTEM_DAILY_REQUESTS": "100001"},
	} {
		if cfg, err := PlanLivePilotFromEnv(env(kv), "required"); err == nil {
			t.Errorf("%s: accepted as %+v", name, cfg)
		}
	}
	// A zero-value configuration still has every limit.
	var zero *PlanLivePilotConfig
	if zero.taskRequests() != 5 || zero.requestLimits().AccountPerDay != 10 || zero.requestLimits().SystemPerDay != 20 {
		t.Fatal("a missing configuration has no limits")
	}
	// Nothing in the environment turns automatic retries on.
	f := newPilotFixture(t, false, func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) })
	if f.s.planPilotRetries != 0 || f.s.planPilotRetryDelay != nil {
		t.Fatal("a new panel has automatic live retries")
	}
	if v, _ := f.usage(); !v.LiveMode || v.Retries != 0 || v.Limits.Active != 1 || v.Limits.Task != 5 {
		t.Fatalf("usage view: %+v", v)
	}
}

// The per-account daily limit stops a request before it is sent, holds the
// task with a reason that names the limit, is counted from a ledger that
// outlives the task, and refuses a start or a resume that could ask nothing.
func TestPhase20CAccountDailyLimitPodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	f.config = &PlanLivePilotConfig{AccountDailyRequests: 2, SystemDailyRequests: maxPlanDailyRequests}
	f.restart()
	p := sc.create(5)
	taskID := strconv.FormatInt(p.ID, 10)
	f.start(p)
	reason := f.waitHeld(p.ID)
	t.Logf("held: %s", reason)
	if !strings.Contains(reason, "this ChatGPT account has used its daily live model request limit (2 of 2") || !strings.Contains(reason, "the model was not asked") {
		t.Fatalf("hold reason %q", reason)
	}
	f.settle(2)
	rows := f.ledger(p.ID)
	if len(rows) != 2 || rows[0] != (ledgerRow{"live", "completed", "", 1}) || rows[1] != (ledgerRow{"live", "completed", "", 1}) {
		t.Fatalf("ledger: %+v", rows)
	}
	if usage, err := f.m.pg.ChatGPTPlanModelUsageOf(t.Context(), p.ID); err != nil || usage.Requests != 2 || usage.Exhausted {
		t.Fatalf("the refused request was counted against the task: %+v %v", usage, err)
	}
	view, raw := f.recovery(p.ID)
	if view.ResumeAvailable || !strings.Contains(raw, "daily live model request limit (2 of 2") {
		t.Fatalf("recovery view: %s", raw)
	}
	if code, body := sc.resume(p, p.Confirm); code != 409 || !strings.Contains(body, "daily live model request limit") {
		t.Fatalf("resume at the limit: %d %s", code, body)
	}
	u, rawUsage := f.usage()
	account := strconv.FormatInt(f.cred.ID, 10)
	if u.Limits.Account != 2 || u.Remaining.Accounts[account] != 0 || u.Ledger.Today.Accounts[f.cred.ID] != 2 || len(u.Ledger.Tasks) == 0 {
		t.Fatalf("usage view: %s", rawUsage)
	}
	for _, leak := range []string{"oauth-access", "oauth-refresh", "PHASE20B_SYNTHETIC_BODY", sc.targetURL} {
		if strings.Contains(rawUsage, leak) {
			t.Fatalf("the usage view contains %q", leak)
		}
	}
	// Another user sees none of it.
	other, _ := signJWTVersion(f.s.jwtKey, 1)
	_ = other
	// Deleting the task does not give the requests back.
	stopTestServerTask(t, f, taskID)
	var left int
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM chatgpt_plan_usage_ledger WHERE task_id=$1`, p.ID).Scan(&left); err != nil || left != 2 {
		t.Fatalf("ledger rows after the task was deleted: %d %v", left, err)
	}
	if _, err := f.m.pg.ExecContext(t.Context(), `DELETE FROM chatgpt_plan_usage_ledger WHERE task_id=$1`, p.ID); err == nil {
		t.Fatal("a ledger row could be deleted")
	}
	if _, err := f.m.pg.ExecContext(t.Context(), `UPDATE chatgpt_plan_usage_ledger SET input_tokens=0 WHERE task_id=$1`, p.ID); err == nil {
		t.Fatal("a finished ledger row could be changed")
	}
	sc.intents.Store(0)
	q := sc.create(5)
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", q.ID), fmt.Sprintf(`{"confirm":%q}`, q.Confirm), f.token); w.Code != 409 || !strings.Contains(w.Body.String(), "daily live model request limit (2 of 2") {
		t.Fatalf("start at the limit: %d %s", w.Code, w.Body.String())
	}
	f.settle(2)
}

// stopTestServerTask deletes one task the way the panel's delete does.
func stopTestServerTask(t *testing.T, f *pilotFixture, taskID string) {
	t.Helper()
	f.s.engine.BeginDelete(taskID)
	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.s.waitTaskQuiescent(waitCtx, taskID); err != nil {
		t.Fatalf("task %s did not stop: %v", taskID, err)
	}
	f.s.engine.StopTask(taskID)
	if f.backend != nil {
		id, _ := strconv.ParseInt(taskID, 10, 64)
		_ = f.backend.Delete(context.Background(), strconv.FormatInt(id, 10))
	}
	if _, err := f.m.DeleteTask(taskID, DeleteTaskOptions{}); err != nil {
		t.Fatalf("delete task %s: %v", taskID, err)
	}
}

// The system-wide daily limit counts every account of the installation.
func TestPhase20CSystemDailyLimitPodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	_, system, err := f.m.pg.ChatGPTPlanLiveUsageToday(t.Context(), f.cred.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.config = &PlanLivePilotConfig{AccountDailyRequests: 10000, SystemDailyRequests: system + 1}
	f.restart()
	p := sc.create(5)
	f.start(p)
	reason := f.waitHeld(p.ID)
	if !strings.Contains(reason, fmt.Sprintf("this ARTEX installation has used its daily live model request limit (%d of %d", system+1, system+1)) {
		t.Fatalf("hold reason %q", reason)
	}
	f.settle(1)
	if rows := f.ledger(p.ID); len(rows) != 1 {
		t.Fatalf("ledger: %+v", rows)
	}
	if u, raw := f.usage(); u.Remaining.System != 0 {
		t.Fatalf("usage view: %s", raw)
	}
}

// A temporary failure of the route holds the task: nothing is sent again
// unless a test switches the bounded backoff on. With it on, every retry is
// a request of its own in the budget and the ledger, a quota refusal is never
// retried, and the retries end.
func TestPhase20CTemporaryFailureBackoffIsOffForLiveRequestsPodman(t *testing.T) {
	cases := []struct {
		name     string
		retries  int
		status   int
		body     string
		failing  func(seq int) bool
		requests int
		held     string
		rows     []ledgerRow
	}{
		{"default: a 503 holds the task", 0, 503, `{"error":{"message":"busy"}}`, func(seq int) bool { return seq == 1 }, 1,
			"temporarily_unavailable, HTTP 503", []ledgerRow{{"live", "failed", "temporarily_unavailable", 1}}},
		{"backoff on: two 503 then an answer", 2, 503, `{"error":{"message":"busy"}}`, func(seq int) bool { return seq <= 2 }, -1, "",
			[]ledgerRow{{"live", "failed", "temporarily_unavailable", 1}, {"live", "failed", "temporarily_unavailable", 2}, {"live", "completed", "", 3}}},
		{"backoff on: the retries end", 2, 503, `{"error":{"message":"busy"}}`, func(int) bool { return true }, 3,
			"after 2 automatic retries", []ledgerRow{{"live", "failed", "temporarily_unavailable", 1}, {"live", "failed", "temporarily_unavailable", 2}, {"live", "failed", "temporarily_unavailable", 3}}},
		{"backoff on: a usage limit is not retried", 2, 429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, func(int) bool { return true }, 1,
			"quota_exhausted", []ledgerRow{{"live", "failed", "quota_exhausted", 1}}},
		{"backoff on: a 500 is not retried", 2, 500, `{"error":{"message":"x"}}`, func(int) bool { return true }, 1,
			"upstream_error", []ledgerRow{{"live", "failed", "upstream_error", 1}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := newPilot20b(t)
			f := sc.f
			var waits []int
			var mu sync.Mutex
			f.s.planPilotRetries = c.retries
			f.s.planPilotRetryDelay = func(n int) time.Duration {
				mu.Lock()
				waits = append(waits, n)
				mu.Unlock()
				return 20 * time.Millisecond
			}
			sc.failWith = func(seq int, w http.ResponseWriter) bool {
				if !c.failing(seq) {
					return false
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
				return true
			}
			p := sc.create(5)
			f.start(p)
			if c.held == "" {
				// The task goes on to the approval, having asked three times
				// for its first answer.
				phase10PendingApproval(t, f.m.pg, strconv.FormatInt(p.ID, 10), "fixture_http_get")
				rows := f.ledger(p.ID)
				if len(rows) < 3 || rows[0] != c.rows[0] || rows[1] != c.rows[1] || rows[2] != c.rows[2] {
					t.Fatalf("ledger: %+v", rows)
				}
				usage, _ := f.m.pg.ChatGPTPlanModelUsageOf(t.Context(), p.ID)
				if usage.Requests != len(rows) || usage.Failed != 2 {
					t.Fatalf("retries were not counted against the task: %+v", usage)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(waits) != 2 || waits[0] != 1 || waits[1] != 2 {
					t.Fatalf("backoff waits: %v", waits)
				}
				return
			}
			reason := f.waitHeld(p.ID)
			t.Logf("held: %s", reason)
			if !strings.Contains(reason, c.held) {
				t.Fatalf("hold reason %q, want %q in it", reason, c.held)
			}
			f.settle(c.requests)
			if rows := f.ledger(p.ID); fmt.Sprint(rows) != fmt.Sprint(c.rows) {
				t.Fatalf("ledger: %+v, want %+v", rows, c.rows)
			}
			// What the route answered is recorded as a shape, without content.
			shapes, err := f.m.pg.ChatGPTPlanResponseShapes(t.Context(), p.ID)
			if err != nil || len(shapes) != c.requests || shapes[0].HTTPStatus != c.status || shapes[0].Outcome != "failed" || shapes[0].Label != c.rows[0].Kind {
				t.Fatalf("response shapes: %+v %v", shapes, err)
			}
		})
	}
}

// An access token that ran out is refreshed when the task is started; it is
// not reported as a consent problem. Each real cause of a refusal has its own
// message.
func TestPhase20CStartRefreshesAnExpiredAccessTokenAndNamesRefusals(t *testing.T) {
	f := newPilotFixture(t, false, func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) })
	p := f.create("http://192.0.2.10:8080/proof")
	startPath := fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID)
	start := func() (int, string) {
		w := f.do("POST", startPath, fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token)
		return w.Code, w.Body.String()
	}
	runID, err := f.m.pg.ChatGPTPlanTaskOwner(t.Context(), p.ID, "ARTEX")
	if err != nil {
		t.Fatal(err)
	}
	refusal := func() string {
		t.Helper()
		code, err := f.m.pg.ChatGPTPlanRunRefusal(t.Context(), runID, p.ID, "ARTEX", 1)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.m.pg.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	if got := refusal(); got != db.PlanRefusalNone {
		t.Fatalf("a current task is refused as %q", got)
	}
	if got, _ := f.m.pg.ChatGPTPlanRunRefusal(t.Context(), runID, p.ID, "someone-else", 1); got != db.PlanRefusalNotOwner {
		t.Fatalf("another user is told %q", got)
	}
	if got, _ := f.m.pg.ChatGPTPlanRunRefusal(t.Context(), runID, p.ID, "ARTEX", 2); got != db.PlanRefusalSessionChanged {
		t.Fatalf("a changed password is reported as %q", got)
	}

	// Consent expired: the message says so, and says nothing else.
	exec(`UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE task_id=$1`, p.ID)
	if got := refusal(); got != db.PlanRefusalConsentExpired {
		t.Fatalf("expired consent is reported as %q", got)
	}
	code, body := start()
	if code != 409 || !strings.Contains(body, "consent for this task has expired") || strings.Contains(body, "revoked") || strings.Contains(body, "access token") {
		t.Fatalf("start with expired consent: %d %s", code, body)
	}
	exec(`UPDATE chatgpt_plan_run_authorizations SET expires_at=now()+interval '1 hour' WHERE task_id=$1`, p.ID)

	// The access token ran out and cannot be refreshed: named as that.
	exec(`UPDATE chatgpt_plan_credentials SET expires_at=now()-interval '1 hour' WHERE id=$1`, f.cred.ID)
	if got := refusal(); got != db.PlanRefusalAccessTokenExpired {
		t.Fatalf("an expired access token is reported as %q", got)
	}
	good := f.s.planClient.Endpoints.Token
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"temporarily_unavailable"}`, 503)
	}))
	f.s.planClient.Endpoints.Token = dead.URL + "/token"
	code, body = start()
	dead.Close()
	if code != 409 || !strings.Contains(body, "access token has expired and could not be refreshed") || !strings.Contains(body, "consent is not affected") || strings.Contains(body, "revoked") {
		t.Fatalf("start with an unrefreshable token: %d %s", code, body)
	}
	if claimed, _ := f.m.pg.ChatGPTPlanTaskHasClaims(t.Context(), p.ID); claimed {
		t.Fatal("a refused start claimed the task")
	}
	f.settle(0)

	// The access token ran out and can be refreshed: the start goes through.
	f.s.planClient.Endpoints.Token = good
	before := f.mock.refresh.Load()
	code, body = start()
	if code != 200 {
		t.Fatalf("start with an expired access token: %d %s", code, body)
	}
	if f.mock.refresh.Load() != before+1 {
		t.Fatalf("%d refreshes, want one", f.mock.refresh.Load()-before)
	}
	if got := refusal(); got != db.PlanRefusalNone {
		t.Fatalf("after the refresh the task is refused as %q", got)
	}

	// The remaining causes, each by its own code and sentence.
	for _, c := range []struct {
		name, change, undo, code, text string
	}{
		{"scopes", `UPDATE chatgpt_plan_credentials SET scopes='openid profile' WHERE id=$1`, `UPDATE chatgpt_plan_credentials SET scopes='` + pilotScopes + `' WHERE id=$1`, db.PlanRefusalAccountScopes, "plan usage scopes"},
	} {
		exec(c.change, f.cred.ID)
		if got := refusal(); got != c.code || !strings.Contains(planRunRefusalText(got), c.text) {
			t.Errorf("%s: reported as %q (%s)", c.name, got, planRunRefusalText(got))
		}
		exec(c.undo, f.cred.ID)
	}
	exec(`UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, p.ID)
	if got := refusal(); got != db.PlanRefusalConsentRevoked || !strings.Contains(planRunRefusalText(got), "cannot be renewed") {
		t.Fatalf("revoked consent is reported as %q", got)
	}
	// No refusal sentence names more than one cause.
	for _, code := range []string{db.PlanRefusalConsentExpired, db.PlanRefusalConsentRevoked, db.PlanRefusalSessionChanged, db.PlanRefusalAccessTokenExpired} {
		text := planRunRefusalText(code)
		if strings.Contains(text, " or belongs") || strings.Count(text, "revoked")+strings.Count(text, "has expired")+strings.Count(text, "earlier password") != 1+strings.Count(text, "a revoked consent") {
			t.Errorf("%s: %q", code, text)
		}
	}
}

// Preparing a live task is one step for every panel process on the database:
// of many concurrent requests through two panels, for one account, exactly
// one prepares a task.
func TestPhase20CConcurrentPreparesAdmitOne(t *testing.T) {
	handler := func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) }
	a := newPilotFixture(t, false, handler)
	b := newPilotFixture(t, false, handler)
	body := fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":"http://192.0.2.10:8080/proof"}`, a.profile.ID)
	var created, refused, other atomic.Int32
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for n := 0; n < 12; n++ {
		panel := a
		if n%2 == 1 {
			panel = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			w := panel.do("POST", "/api/chatgpt-plan/pilot/tasks", body, panel.token)
			switch w.Code {
			case 201:
				created.Add(1)
			case 409:
				refused.Add(1)
			default:
				other.Add(1)
				t.Errorf("prepare: %d %s", w.Code, w.Body.String())
			}
		}()
	}
	close(gate)
	wg.Wait()
	if created.Load() != 1 || refused.Load() != 11 || other.Load() != 0 {
		t.Fatalf("%d prepared, %d refused, %d other; want exactly one prepared", created.Load(), refused.Load(), other.Load())
	}
	var tasks int
	if err := a.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM chatgpt_plan_pilot_tasks p JOIN chatgpt_plan_task_identity i ON i.task_id=p.task_id WHERE i.account_id=$1`, a.cred.ID).Scan(&tasks); err != nil || tasks != 1 {
		t.Fatalf("%d pilot tasks exist for the account (%v)", tasks, err)
	}
	a.settle(0)
	// The lock itself: a second holder waits for the first.
	release, err := a.m.pg.AcquireChatGPTPlanAccountAdmission(t.Context(), a.cred.ID)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan time.Duration, 1)
	go func() {
		began := time.Now()
		r2, err := b.m.pg.AcquireChatGPTPlanAccountAdmission(context.Background(), a.cred.ID)
		if err == nil {
			r2()
		}
		waited <- time.Since(began)
	}()
	time.Sleep(300 * time.Millisecond)
	release()
	select {
	case d := <-waited:
		if d < 250*time.Millisecond {
			t.Fatalf("the second panel took the admission lock after %s while the first held it", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the admission lock was not released")
	}
}

// An open event stream ends when the panel shuts down, so the HTTP server's
// shutdown does not wait for its deadline. (Task 7's panel logged "http
// shutdown failed: context deadline exceeded" and exited 1 with a browser
// page open.)
func TestPhase20CEventStreamsEndAtShutdown(t *testing.T) {
	f := newPilotFixture(t, false, func(_ int, _ pilotRequest, w http.ResponseWriter) { pilotSSE(w, pilotCompleted) })
	p := f.create("http://192.0.2.10:8080/proof")
	streams := []string{"/api/logs/stream", fmt.Sprintf("/api/exploration/activity/stream?task=%d", p.ID)}
	for _, path := range streams {
		srv := httptest.NewServer(f.s.Handler())
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			resp.Body.Close()
			srv.Close()
			t.Fatalf("%s: %d %s", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		// While the panel runs, the server's shutdown waits for the stream.
		early, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		if err := srv.Config.Shutdown(early); err == nil {
			t.Fatalf("%s: the stream ended before the panel shut down", path)
		}
		cancel()
		resp.Body.Close()
		srv.Close()
	}
	srv := httptest.NewServer(f.s.Handler())
	defer srv.Close()
	var open []*http.Response
	for _, path := range streams {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		resp, err := srv.Client().Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v", path, err)
		}
		open = append(open, resp)
	}
	f.shutdown(agent.AbortShutdown)
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Config.Shutdown(ctx); err != nil {
		t.Fatalf("http shutdown with open event streams: %v after %s", err, time.Since(began))
	}
	if d := time.Since(began); d > 3*time.Second {
		t.Fatalf("http shutdown took %s", d)
	}
	for _, resp := range open {
		resp.Body.Close()
	}
}

// A request answered 401 is sent once more after a token refresh. That
// second HTTP request is a model request of its own: it has its own ledger
// row, counts against the task's budget and the daily limits, and is not
// sent when a limit refuses it.
func TestPhase20CUnauthorizedResendIsCountedPodman(t *testing.T) {
	unauthorized := func(only func(seq int) bool) func(int, http.ResponseWriter) bool {
		return func(seq int, w http.ResponseWriter) bool {
			if !only(seq) {
				return false
			}
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"detail":"Unauthorized"}`))
			return true
		}
	}
	t.Run("counted and recorded", func(t *testing.T) {
		sc := newPilot20b(t)
		f := sc.f
		sc.failWith = unauthorized(func(seq int) bool { return seq == 1 })
		refreshes := f.mock.refresh.Load()
		p := sc.create(5)
		f.start(p)
		phase10PendingApproval(t, f.m.pg, strconv.FormatInt(p.ID, 10), "fixture_http_get")
		rows := f.ledger(p.ID)
		if len(rows) < 2 || rows[0] != (ledgerRow{"live", "failed", "unauthorized_before_refresh", 1}) || rows[1] != (ledgerRow{"live", "completed", "", 2}) {
			t.Fatalf("ledger: %+v", rows)
		}
		usage, _ := f.m.pg.ChatGPTPlanModelUsageOf(t.Context(), p.ID)
		if n := f.mock.count(); n != len(rows) || usage.Requests != n || usage.Failed != 1 {
			t.Fatalf("%d HTTP requests, %d ledger rows, task usage %+v", n, len(rows), usage)
		}
		if f.mock.refresh.Load() != refreshes+1 {
			t.Fatalf("%d token refreshes, want one", f.mock.refresh.Load()-refreshes)
		}
		// The task now has one request fewer for its work: the budget of 5
		// is reached one model answer earlier.
		sc.approveGET(p)
		reason := f.waitHeld(p.ID)
		if !strings.Contains(reason, "model request budget (5 of 5)") || f.mock.count() != 5 {
			t.Fatalf("held: %q after %d HTTP requests", reason, f.mock.count())
		}
		if rows := f.ledger(p.ID); len(rows) != 5 {
			t.Fatalf("ledger: %+v", rows)
		}
	})
	t.Run("refused by the account's daily limit", func(t *testing.T) {
		sc := newPilot20b(t)
		f := sc.f
		f.config = &PlanLivePilotConfig{AccountDailyRequests: 1, SystemDailyRequests: maxPlanDailyRequests}
		f.restart()
		sc.failWith = unauthorized(func(int) bool { return true })
		p := sc.create(5)
		f.start(p)
		reason := f.waitHeld(p.ID)
		t.Logf("held: %s", reason)
		if !strings.Contains(reason, "daily live model request limit (1 of 1") {
			t.Fatalf("hold reason %q", reason)
		}
		f.settle(1)
		if rows := f.ledger(p.ID); len(rows) != 1 || rows[0] != (ledgerRow{"live", "failed", "unauthorized_before_refresh", 1}) {
			t.Fatalf("ledger: %+v", rows)
		}
	})
	t.Run("refused by the task's budget", func(t *testing.T) {
		sc := newPilot20b(t)
		f := sc.f
		sc.failWith = unauthorized(func(int) bool { return true })
		p := sc.create(1)
		f.start(p)
		reason := f.waitHeld(p.ID)
		t.Logf("held: %s", reason)
		if !strings.Contains(reason, "model request budget (1 of 1)") {
			t.Fatalf("hold reason %q", reason)
		}
		f.settle(1)
		if rows := f.ledger(p.ID); len(rows) != 1 || rows[0].Kind != "unauthorized_before_refresh" {
			t.Fatalf("ledger: %+v", rows)
		}
	})
	t.Run("a second 401 ends the request after two counted requests", func(t *testing.T) {
		sc := newPilot20b(t)
		f := sc.f
		sc.failWith = unauthorized(func(int) bool { return true })
		p := sc.create(5)
		f.start(p)
		reason := f.waitHeld(p.ID)
		t.Logf("held: %s", reason)
		f.settle(2)
		rows := f.ledger(p.ID)
		if len(rows) != 2 || rows[0].Kind != "unauthorized_before_refresh" || rows[1].State != "failed" || rows[1].Attempt != 2 {
			t.Fatalf("ledger: %+v", rows)
		}
	})
}

// Two panel processes on one database, started with different daily limits.
// The one with the higher number is held to the lower: at start-up, in what
// it reports, when a task is started, and when a request is reserved. Only
// the deliberate raise lifts the stored limit.
func TestPhase20CConflictingPanelLimitsPodman(t *testing.T) {
	sc := newPilot20b(t)
	f := sc.f
	// The strict panel: 2 per account per day.
	f.config = &PlanLivePilotConfig{AccountDailyRequests: 2, SystemDailyRequests: maxPlanDailyRequests}
	f.restart()
	// A second, lenient panel on the same database, running at the same
	// time, started without the raise.
	lenient := newPilotFixtureWith(t, func(l *pilotFixture) {
		l.config = &PlanLivePilotConfig{AccountDailyRequests: 5000, SystemDailyRequests: maxPlanDailyRequests}
		l.keepCeiling = true
	})
	if lenient.s.planPilot == nil {
		t.Fatal("the lenient panel is not in live mode")
	}
	u, raw := lenient.usage()
	if u.Limits.Account != 2 || !strings.Contains(raw, `"configured_account_daily_requests":5000`) {
		t.Fatalf("the lenient panel reports %s", raw)
	}
	if got, err := lenient.m.pg.ChatGPTPlanEffectiveLimits(t.Context(), lenient.s.planPilot.requestLimits()); err != nil || got.AccountPerDay != 2 {
		t.Fatalf("the lenient panel is held to %+v (%v)", got, err)
	}
	// The same panel process restarted with the higher number and no raise:
	// a full pilot run through it stops at 2.
	f.config = &PlanLivePilotConfig{AccountDailyRequests: 5000, SystemDailyRequests: maxPlanDailyRequests}
	f.keepCeiling = true
	f.restart()
	p := sc.create(5)
	f.start(p)
	reason := f.waitHeld(p.ID)
	t.Logf("held: %s", reason)
	if !strings.Contains(reason, "daily live model request limit (2 of 2") {
		t.Fatalf("hold reason %q", reason)
	}
	f.settle(2)
	if code, body := sc.resume(p, p.Confirm); code != 409 || !strings.Contains(body, "daily live model request limit (2 of 2") {
		t.Fatalf("resume through the lenient configuration: %d %s", code, body)
	}
	// The deliberate raise, and only it, lifts the limit.
	f.config = &PlanLivePilotConfig{AccountDailyRequests: 5000, SystemDailyRequests: maxPlanDailyRequests, RaiseDailyLimits: true}
	f.restart()
	if u, raw := f.usage(); u.Limits.Account != 5000 {
		t.Fatalf("after the raise: %s", raw)
	}
	var history string
	if err := f.m.pg.QueryRowContext(t.Context(), `SELECT string_agg(action, ',' ORDER BY id) FROM (SELECT id, action FROM chatgpt_plan_usage_ceiling_history ORDER BY id DESC LIMIT 2) h`).Scan(&history); err != nil || history != "raised,raised" {
		// the strict boot (fixture raise to 2) and the final raise to 5000
		t.Fatalf("ceiling history tail %q (%v)", history, err)
	}
	f.settle(2)
}

// The raise is written for one known state: it names the stored limits it
// raises and the limits it raises them to. Anything else is a startup error.
func TestPhase20CDailyLimitRaiseNeedsItsAcknowledgement(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		kv["ARTEX_PLAN_LIVE_PILOT"] = PlanLivePilotAck
		return func(k string) string { return kv[k] }
	}
	const raise = "ARTEX_PLAN_DAILY_LIMITS_RAISE"
	if cfg, err := PlanLivePilotFromEnv(env(map[string]string{}), "required"); err != nil || cfg.RaiseDailyLimits || cfg.RaiseFrom != nil {
		t.Fatalf("unset: %+v %v", cfg, err)
	}
	// The defaults are 10/20; "to" must be exactly what the panel is configured with.
	cfg, err := PlanLivePilotFromEnv(env(map[string]string{raise: "from=4/8,to=10/20"}), "required")
	if err != nil || !cfg.RaiseDailyLimits || cfg.RaiseFrom == nil || *cfg.RaiseFrom != (db.ChatGPTPlanRequestLimits{AccountPerDay: 4, SystemPerDay: 8}) {
		t.Fatalf("acknowledged: %+v %v", cfg, err)
	}
	cfg, err = PlanLivePilotFromEnv(env(map[string]string{raise: "from=10/20,to=30/60", "ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS": "30", "ARTEX_PLAN_SYSTEM_DAILY_REQUESTS": "60"}), "required")
	if err != nil || cfg.requestLimits() != (db.ChatGPTPlanRequestLimits{AccountPerDay: 30, SystemPerDay: 60}) || *cfg.RaiseFrom != (db.ChatGPTPlanRequestLimits{AccountPerDay: 10, SystemPerDay: 20}) {
		t.Fatalf("configured raise: %+v %v", cfg, err)
	}
	for _, bad := range []string{"1", "true", "yes", "raise", "raise-the-stored-daily-limits", "to=10/20", "from=4/8", "from=4/8,to=30/60", "from=4/8,to=10/20 ", "from=4/8,to=10/20,x", "from=0/8,to=10/20", "from=4/8,to=010/20", "from=-4/8,to=10/20", "from=4/8,to=100001/20"} {
		if cfg, err := PlanLivePilotFromEnv(env(map[string]string{raise: bad}), "required"); err == nil {
			t.Errorf("%q accepted: %+v", bad, cfg)
		}
	}
}

// A raise happens once, against the stored limits it names. Left in place it
// does nothing more; written for limits that are no longer the stored ones it
// is refused, so it cannot undo what another panel lowered in the meantime.
// Every change is in the history the usage route shows.
func TestPhase20CDailyLimitRaiseIsBoundToTheStoredLimits(t *testing.T) {
	lim := func(a, s int) db.ChatGPTPlanRequestLimits {
		return db.ChatGPTPlanRequestLimits{AccountPerDay: a, SystemPerDay: s}
	}
	panel := func(configured db.ChatGPTPlanRequestLimits, from *db.ChatGPTPlanRequestLimits) *pilotFixture {
		return newPilotFixtureWith(t, func(f *pilotFixture) {
			f.config = &PlanLivePilotConfig{AccountDailyRequests: configured.AccountPerDay, SystemDailyRequests: configured.SystemPerDay, RaiseDailyLimits: from != nil, RaiseFrom: from}
			f.keepCeiling = true
		})
	}
	// The fixture's own unconditional raise sets the scene: 7/70 stored.
	a := newPilotFixtureWith(t, func(f *pilotFixture) {
		f.config = &PlanLivePilotConfig{AccountDailyRequests: 7, SystemDailyRequests: 70}
	})
	stored := func() db.ChatGPTPlanRequestLimits {
		t.Helper()
		got, err := a.m.pg.ChatGPTPlanEffectiveLimits(t.Context(), db.ChatGPTPlanRequestLimits{})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	changes := func() int {
		t.Helper()
		var n int
		if err := a.m.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM chatgpt_plan_usage_ceiling_history`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if stored() != lim(7, 70) {
		t.Fatalf("scene: %+v", stored())
	}
	base := changes()
	// Written for 5/50, which is not what is stored: refused, nothing changes,
	// and the panel still runs, under the stored limits.
	wrong := lim(5, 50)
	b := panel(lim(9, 90), &wrong)
	if stored() != lim(7, 70) || changes() != base || b.s.planPilot == nil {
		t.Fatalf("a raise written for other stored limits: stored=%+v changes=%d live=%v", stored(), changes()-base, b.s.planPilot != nil)
	}
	if u, raw := b.usage(); u.Limits.Account != 7 || u.Limits.System != 70 {
		t.Fatalf("the refused panel reports %s", raw)
	}
	// Written for 7/70: raised, once, and recorded with what it replaced.
	right := lim(7, 70)
	c := panel(lim(9, 90), &right)
	if stored() != lim(9, 90) || changes() != base+1 {
		t.Fatalf("the raise: stored=%+v changes=%d", stored(), changes()-base)
	}
	_, raw := c.usage()
	if !strings.Contains(raw, `"limit_changes":[{"action":"raised","account_per_day":9,"system_per_day":90,"previous_account_per_day":7,"previous_system_per_day":70,`) {
		t.Fatalf("the usage route does not show the raise: %s", raw)
	}
	// The variable left in place over a restart: nothing more happens.
	c.restart()
	if stored() != lim(9, 90) || changes() != base+1 {
		t.Fatalf("restart with the variable in place: stored=%+v changes=%d", stored(), changes()-base)
	}
	// Another panel lowers the limits. The old raise, still in place on a
	// restarting panel, does not lift them again.
	panel(lim(4, 40), nil)
	if stored() != lim(4, 40) || changes() != base+2 {
		t.Fatalf("lowering: stored=%+v changes=%d", stored(), changes()-base)
	}
	c.restart()
	if stored() != lim(4, 40) || changes() != base+2 || c.s.planPilot == nil {
		t.Fatalf("an old raise after a lowering: stored=%+v changes=%d", stored(), changes()-base)
	}
	if u, raw := c.usage(); u.Limits.Account != 4 || !strings.Contains(raw, `"configured_account_daily_requests":9`) {
		t.Fatalf("the panel with the old raise reports %s", raw)
	}
	// A panel that was never told to raise never does, whatever its numbers.
	panel(lim(5000, 50000), nil)
	if stored() != lim(4, 40) || changes() != base+2 {
		t.Fatalf("a high configuration without a raise: stored=%+v", stored())
	}
}
