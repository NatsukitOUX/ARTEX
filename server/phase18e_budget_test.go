package server

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// Extending a task's model request budget is the owner's explicit decision
// and changes nothing but the budget.
func TestPlanOperatorBudgetExtension(t *testing.T) {
	f := newPlanOpFixture(t)
	mine := f.uncertain("ARTEX", "started")
	theirs := f.uncertain("someone-else", "started")
	path := func(o *planOpTask) string { return fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery/budget", o.id) }
	usage := func(o *planOpTask) db.ChatGPTPlanModelUsage {
		t.Helper()
		w := f.do("GET", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery", o.id), "", f.token)
		var view struct {
			ModelUsage db.ChatGPTPlanModelUsage `json:"model_usage"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil {
			t.Fatalf("recovery view: %d %s", w.Code, w.Body.String())
		}
		return view.ModelUsage
	}
	if u := usage(mine); u.Limit != db.DefaultChatGPTPlanModelRequests || u.Requests != 0 || u.Exhausted {
		t.Fatalf("usage before: %+v", u)
	}
	const good = `{"consent":true,"add_requests":10,"justification":"ten more to finish"}`
	if w := f.do("POST", path(mine), good, ""); w.Code != 401 {
		t.Fatalf("no session: %d", w.Code)
	}
	if w := f.do("POST", path(theirs), good, f.token); w.Code != 403 {
		t.Fatalf("another owner's task: %d", w.Code)
	}
	for name, body := range map[string]string{
		"no consent":       `{"consent":false,"add_requests":10,"justification":"x"}`,
		"zero":             `{"consent":true,"add_requests":0,"justification":"x"}`,
		"negative":         `{"consent":true,"add_requests":-5,"justification":"x"}`,
		"too many":         `{"consent":true,"add_requests":1001,"justification":"x"}`,
		"no justification": `{"consent":true,"add_requests":10,"justification":" "}`,
		"unknown field":    `{"consent":true,"add_requests":10,"justification":"x","max_requests":100000}`,
	} {
		if w := f.do("POST", path(mine), body, f.token); w.Code != 400 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if u := usage(mine); u.Limit != db.DefaultChatGPTPlanModelRequests || u.Extensions != 0 {
		t.Fatalf("a refused extension changed the budget: %+v", u)
	}
	if w := f.do("POST", path(mine), good, f.token); w.Code != 200 || !strings.Contains(w.Body.String(), `"accepted"`) {
		t.Fatalf("extension: %d %s", w.Code, w.Body.String())
	}
	if u := usage(mine); u.Limit != db.DefaultChatGPTPlanModelRequests+10 || u.Extensions != 1 {
		t.Fatalf("usage after: %+v", u)
	}
	// Nothing else moved: still held, call still uncertain, no attempt.
	mine.untouched("budget extension")
	theirs.untouched("budget extension")
	// With expired consent the budget cannot be extended.
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE task_id=$1`, mine.id); err != nil {
		t.Fatal(err)
	}
	if w := f.do("POST", path(mine), good, f.token); w.Code != 409 {
		t.Fatalf("expired consent: %d %s", w.Code, w.Body.String())
	}
	if u := usage(mine); u.Extensions != 1 {
		t.Fatalf("an extension was recorded under expired consent: %+v", u)
	}
}

// The shipped binary stops asking the model when a guarded task's budget is
// used, holds the task, and continues only after its owner extends the budget
// and resumes it. Nothing that already ran is run again.
func TestPhase18EModelBudgetShipped(t *testing.T) {
	if os.Getenv("ARTEX_PHASE18_PANEL_BINARY") == "" {
		t.Skip("needs the shipped panel binary")
	}
	h := newP17eHarness(t)
	sc := h.scenario(t, "model-budget")
	sc.budget = 5
	p := sc.start("", "")
	sc.decide(p, sc.waitApproval("pending"), true)
	sc.waitFor("the task to be held at its budget", 150*time.Second, func() bool {
		s := sc.snap()
		return s.Hold && s.Paused && len(s.Blocks) > 0
	})
	held := sc.snap()
	sc.log("budget used", held)
	if held.MockCalls != 5 || held.Hits != 1 || held.Findings != 1 || held.Goal == "met" || !strings.Contains(strings.Join(held.Blocks, " "), "model request budget (5 of 5)") {
		t.Fatalf("at the budget: %s", held)
	}
	time.Sleep(5 * time.Second)
	if again := sc.snap(); again.MockCalls != 5 {
		t.Fatalf("the model was asked after the budget was used: %s", again)
	}
	// Resuming without a larger budget holds the task again and asks nothing.
	if r := sc.shippedResume(p, sc.root, 1); r.Error != "" {
		t.Logf("[%s] resume at the budget refused: %s", sc.name, r.Error)
	}
	sc.waitFor("the task to be held again", 60*time.Second, func() bool { s := sc.snap(); return s.Hold && s.Paused })
	if again := sc.snap(); again.MockCalls != 5 || again.Hits != 1 {
		t.Fatalf("resume at the budget asked the model: %s", again)
	}
	code, body := sc.api(p, "POST", sc.recoveryPath("/budget"), `{"consent":true,"add_requests":20,"justification":"finish the validation task"}`)
	if code != 200 {
		t.Fatalf("extend: %d %s", code, body)
	}
	if r := sc.shippedResume(p, sc.root, 2); r.Error != "" {
		t.Fatalf("resume after the extension: %s", r.Error)
	}
	sc.waitFor("the goal to be met", 180*time.Second, func() bool { s := sc.snap(); return s.Goal == "met" && s.Status == "done" })
	after := sc.snap()
	sc.log("finished", after)
	if after.Hits != 1 || after.HTTPGetIssued != 1 || len(after.Approvals) != 1 || after.Dispatches != 1 || after.Findings != 1 || after.Bindings != 1 || !after.Lineage {
		t.Fatalf("after the extension: %s", after)
	}
	var requests, failed int
	if err := h.pg.QueryRowContext(t.Context(), `SELECT count(*), count(*) FILTER (WHERE state<>'completed') FROM chatgpt_plan_model_requests WHERE task_id=$1`, sc.taskID()).Scan(&requests, &failed); err != nil {
		t.Fatal(err)
	}
	if requests != after.MockCalls || failed != 0 {
		t.Fatalf("metered %d requests (%d not completed), the mock served %d", requests, failed, after.MockCalls)
	}
	sc.stop(p)
}
