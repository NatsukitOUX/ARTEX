package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/faultpoint"
	"github.com/Autumn-27/artex/sandbox"
)

// TestPhase17FOperatorRetry drives the operator recovery routes against the
// real processes of TestPhase17ERestartCheckpoints: the panel as its own
// operating-system process (killed with SIGKILL), the built runner, rootless
// Podman worker and proxy containers, PostgreSQL, and the counting target on
// the isolated address. The model is the same mock Responses endpoint.
//
// Every scenario starts the same way: the target performs the operation, the
// panel is killed before it hears of it, and a new panel is started. From there
// everything the operator does goes through the panel's HTTP API with a login
// session token, exactly as the console does it.
func TestPhase17FOperatorRetry(t *testing.T) {
	h := newP17eHarness(t)

	// The authorised retry runs as a distinct linked attempt, after a fresh
	// human approval, exactly once; the original execution stays uncertain and
	// cannot be started again.
	t.Run("retry_runs_as_a_new_linked_attempt", func(t *testing.T) {
		sc := h.scenario(t, "retry")
		p2, before := sc.toUncertain(p17eChildConfig{})
		call := sc.uncertainCall(p2)
		if !call.Retry.Eligible || call.Receipt == nil || call.Receipt.State != "started" || call.Receipt.ID != before.Admissions[0] || call.Evidence == nil {
			t.Fatalf("outcome shown before the decision: %+v retry=%+v", call, call.Retry)
		}
		// Ordinary task control is refused.
		if code, body := sc.api(p2, "POST", "/api/tasks/"+sc.taskID()+"/control", `{"action":"resume"}`); code != 409 {
			t.Fatalf("ordinary resume of the held task: %d %s", code, body)
		}
		// Concurrent operator decisions and repeated clicks.
		const clicks = 8
		var wg sync.WaitGroup
		codes := make([]int, clicks)
		for n := range clicks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[n], _ = sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true)
			}()
		}
		wg.Wait()
		accepted := 0
		for _, code := range codes {
			if code == 201 {
				accepted++
			} else if code != 409 {
				t.Fatalf("concurrent retry decisions: %v", codes)
			}
		}
		attempts := sc.attempts()
		if accepted != 1 || len(attempts) != 1 {
			t.Fatalf("%d decisions accepted, %d attempts: %v", accepted, len(attempts), codes)
		}
		if code, body := sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true); code != 409 || !strings.Contains(body, "already exists") {
			t.Fatalf("click after the decision: %d %s", code, body)
		}
		// The decision alone ran nothing.
		time.Sleep(2 * time.Second)
		mid := sc.snap()
		if mid.Hits != 1 || len(mid.Admissions) != 1 || !mid.Hold || !mid.Paused || mid.Dispatches != 1 || len(mid.Approvals) != 1 || mid.MockCalls != before.MockCalls {
			t.Fatalf("retry decision had an effect before resume and approval: %s", mid)
		}
		sc.log("retry attempt recorded, nothing run", mid)
		if code, body := sc.operatorResume(p2, "continue with the authorized retry"); code != 200 {
			t.Fatalf("resume after the retry decision: %d %s", code, body)
		}
		// The re-issued call waits for a human; nothing runs until then.
		approval := sc.waitApproval("pending")
		time.Sleep(time.Second)
		waiting := sc.snap()
		if approval == before.Approvals[0].ID || waiting.Hits != 1 || len(waiting.Admissions) != 1 || waiting.Dispatches != 1 || waiting.HTTPGetIssued != 1 {
			t.Fatalf("retry ran, or reused the original approval, before a new decision: %s", waiting)
		}
		sc.decide(p2, approval, true)
		after := sc.wantRetryCompleted(p2, before, attempts[0])
		sc.log("retry completed", after)
		sc.stop(p2)
	})

	// The panel is killed right after the retry decision. The attempt survives
	// as recorded, runs nothing, and a denied approval ends it without a trace
	// of execution.
	t.Run("retry_denied_after_restart", func(t *testing.T) {
		sc := h.scenario(t, "retry-denied")
		p2, before := sc.toUncertain(p17eChildConfig{})
		call := sc.uncertainCall(p2)
		if code, body := sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true); code != 201 {
			t.Fatalf("retry decision: %d %s", code, body)
		}
		sc.kill(p2, "retry decided, not resumed", sc.snap())
		p3 := sc.recover(p17eChildConfig{NoResume: true})
		view := sc.view(p3)
		attempts := sc.attempts()
		if len(attempts) != 1 || attempts[0].ExecutionID != "" || len(view.Attempts) != 1 || !view.ResumeAvailable {
			t.Fatalf("attempt after a restart: %+v view blocked=%v", attempts, view.ResumeBlocked)
		}
		for _, c := range view.Calls {
			if c.RetryOfAttempt == attempts[0].ID && (c.Class != PlanActionNotStarted || c.Decision != "safe_resume") {
				t.Fatalf("re-issued call after a restart: %+v", c)
			}
		}
		if code, body := sc.operatorResume(p3, "continue with the authorized retry"); code != 200 {
			t.Fatalf("resume: %d %s", code, body)
		}
		approval := sc.waitApproval("pending")
		calls := sc.snap().MockCalls
		sc.decide(p3, approval, false)
		sc.waitFor("the denied retry to be reported to the model", 60*time.Second, func() bool { return sc.snap().MockCalls > calls })
		time.Sleep(2 * time.Second)
		after := sc.snap()
		if after.Hits != 1 || len(after.Admissions) != 1 || after.Dispatches != 1 || len(after.Approvals) != 2 || after.Approvals[1].Status != "denied" ||
			after.HTTPGetIssued != 1 || after.Findings != 0 || sc.attempts()[0].ExecutionID != "" {
			t.Fatalf("denied retry left a trace of execution: %s", after)
		}
		if after.Admissions[0] != before.Admissions[0] {
			t.Fatalf("original admission replaced: %s", after)
		}
		sc.log("retry denied", after)
		sc.stop(p3)
	})

	// The panel is killed after the retry execution was admitted and before it
	// started. The new panel starts that same execution, once.
	t.Run("retry_interrupted_before_execution", func(t *testing.T) {
		sc := h.scenario(t, "retry-killed")
		p2, before := sc.toUncertain(p17eChildConfig{Barrier: faultpoint.PlanAdmitted})
		call := sc.uncertainCall(p2)
		if code, body := sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true); code != 201 {
			t.Fatalf("retry decision: %d %s", code, body)
		}
		if code, body := sc.operatorResume(p2, "continue with the authorized retry"); code != 200 {
			t.Fatalf("resume: %d %s", code, body)
		}
		sc.decide(p2, sc.waitApproval("pending"), true)
		sc.waitBarrier(p2)
		at := sc.snap()
		attempt := sc.attempts()[0]
		if at.Hits != 1 || len(at.Admissions) != 2 || attempt.ExecutionID != at.Admissions[1] || sc.receipt(at.Admissions[1]) != "reserved" || sc.receipt(at.Admissions[0]) != "started" {
			t.Fatalf("state at the retry checkpoint: %s attempt=%+v", at, attempt)
		}
		sc.kill(p2, "retry admitted, not started", at)
		p3 := sc.recover(p17eChildConfig{NoResume: true})
		for _, c := range sc.view(p3).Calls {
			if c.RetryOfAttempt == attempt.ID && (c.Class != PlanActionNotStarted || c.Receipt == nil || c.Receipt.State != "reserved" || c.Decision != "safe_resume") {
				t.Fatalf("interrupted retry in the recovery view: %+v", c)
			}
		}
		if code, body := sc.operatorResume(p3, "the retry execution never started"); code != 200 {
			t.Fatalf("resume of the interrupted retry: %d %s", code, body)
		}
		after := sc.wantRetryCompleted(p3, before, attempt)
		if after.Admissions[1] != at.Admissions[1] {
			t.Fatalf("retry execution %s replaced by %s", at.Admissions[1], after.Admissions[1])
		}
		sc.log("interrupted retry completed", after)
		sc.stop(p3)
	})

	// The task's scope changes after the retry decision. The retry may run only
	// the request that was originally admitted, scope included.
	t.Run("retry_refused_after_scope_change", func(t *testing.T) {
		sc := h.scenario(t, "retry-scope")
		p2, before := sc.toUncertain(p17eChildConfig{})
		call := sc.uncertainCall(p2)
		if code, body := sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true); code != 201 {
			t.Fatalf("retry decision: %d %s", code, body)
		}
		if err := os.WriteFile(filepath.Join(sc.root, "ctl", "add-scope"), []byte("192.0.2.77"), 0o600); err != nil {
			t.Fatal(err)
		}
		sc.waitFile(p2, sc.root, "add-scope-done", "the scope change")
		if code, body := sc.operatorResume(p2, "continue with the authorized retry"); code != 200 {
			t.Fatalf("resume: %d %s", code, body)
		}
		sc.decide(p2, sc.waitApproval("pending"), true)
		after := sc.wantRetryRefused(before, "scope changed")
		sc.log("retry refused", after)
		sc.stop(p2)
	})

	// The runner loses its ledger after the retry decision, so the original
	// execution's receipt can no longer be read when the retry is reached.
	t.Run("retry_refused_when_original_receipt_is_gone", func(t *testing.T) {
		sc := h.scenario(t, "retry-receipt")
		p2, before := sc.toUncertain(p17eChildConfig{})
		call := sc.uncertainCall(p2)
		if code, body := sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true); code != 201 {
			t.Fatalf("retry decision: %d %s", code, body)
		}
		sc.killRunner()
		if err := os.RemoveAll(filepath.Join(sc.root, "ledger")); err != nil {
			t.Fatal(err)
		}
		sc.startRunner()
		if code, body := sc.operatorResume(p2, "continue with the authorized retry"); code != 200 {
			t.Fatalf("resume: %d %s", code, body)
		}
		sc.decide(p2, sc.waitApproval("pending"), true)
		after := sc.wantRetryRefused(before, "original execution")
		sc.log("retry refused", after)
		sc.stop(p2)
	})

	// Consent is revoked after the retry decision.
	t.Run("retry_refused_after_consent_revoked", func(t *testing.T) {
		sc := h.scenario(t, "retry-revoked")
		p2, before := sc.toUncertain(p17eChildConfig{})
		call := sc.uncertainCall(p2)
		if code, body := sc.operatorRetry(p2, call, call.Retry.ReviewDigest, true); code != 201 {
			t.Fatalf("retry decision: %d %s", code, body)
		}
		if _, err := h.pg.ExecContext(t.Context(), `UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, sc.state().TaskID); err != nil {
			t.Fatal(err)
		}
		if code, body := sc.operatorResume(p2, "continue with the authorized retry"); code != 409 || !strings.Contains(body, `"outcome":"blocked"`) {
			t.Fatalf("resume after consent was revoked: %d %s", code, body)
		}
		if code, body := sc.api(p2, "POST", "/api/tasks/"+sc.taskID()+"/control", `{"action":"resume"}`); code != 409 {
			t.Fatalf("ordinary resume after consent was revoked: %d %s", code, body)
		}
		time.Sleep(2 * time.Second)
		after := sc.snap()
		if after.Hits != 1 || len(after.Admissions) != 1 || !after.Hold || !after.Paused || after.MockCalls != before.MockCalls || len(after.Approvals) != 1 {
			t.Fatalf("revoked consent did not stop the retry: %s", after)
		}
		sc.log("retry stopped by revoked consent", after)
		sc.stop(p2)
	})
}

// api calls the panel's HTTP API with the login session token.
func (sc *p17eScenario) api(p *p17ePanel, method, path, body string) (int, string) {
	sc.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, p.ready.URL+path, strings.NewReader(body))
	if err != nil {
		sc.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.ready.JWT)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		sc.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (sc *p17eScenario) recoveryPath(suffix string) string {
	return "/api/chatgpt-plan/tasks/" + sc.taskID() + "/recovery" + suffix
}

func (sc *p17eScenario) view(p *p17ePanel) planRecoveryView {
	sc.t.Helper()
	code, body := sc.api(p, "GET", sc.recoveryPath(""), "")
	if code != 200 {
		sc.t.Fatalf("recovery view: %d %s", code, body)
	}
	var v planRecoveryView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		sc.t.Fatal(err)
	}
	return v
}

// uncertainCall returns the one uncertain action that has no retry attempt.
func (sc *p17eScenario) uncertainCall(p *p17ePanel) planRecoveryCallView {
	sc.t.Helper()
	var found []planRecoveryCallView
	for _, c := range sc.view(p).Calls {
		if c.CallState == db.PlanCallUncertain && c.Retry != nil && c.Retry.Attempt == nil {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		sc.t.Fatalf("%d uncertain actions without an attempt: %s", len(found), sc.snap())
	}
	return found[0]
}

func (sc *p17eScenario) operatorResume(p *p17ePanel, why string) (int, string) {
	sc.t.Helper()
	code, body := sc.api(p, "POST", sc.recoveryPath("/resume"), fmt.Sprintf(`{"decision":"resume","justification":%q}`, why))
	sc.t.Logf("[%s] operator resume through panel pid %d: %d %s", sc.name, p.pid, code, strings.TrimSpace(body))
	return code, body
}

func (sc *p17eScenario) operatorRetry(p *p17ePanel, call planRecoveryCallView, digest string, log bool) (int, string) {
	sc.t.Helper()
	code, body := sc.api(p, "POST", sc.recoveryPath("/retry"), fmt.Sprintf(`{"decision":"retry","response_id":%d,"tool_use_id":%q,"justification":"the target shows one request and no response was delivered","acknowledge_duplicate_effect":true,"consent":true,"review_digest":%q}`,
		call.ResponseID, call.ToolUseID, digest))
	if log {
		sc.t.Logf("[%s] operator retry decision through panel pid %d: %d %s", sc.name, p.pid, code, strings.TrimSpace(body))
	}
	return code, body
}

func (sc *p17eScenario) attempts() []db.ChatGPTPlanRetryAttempt {
	sc.t.Helper()
	a, err := sc.h.pg.ChatGPTPlanRetryAttempts(context.Background(), sc.state().TaskID)
	if err != nil {
		sc.t.Fatal(err)
	}
	return a
}

func (sc *p17eScenario) receipt(execution string) string {
	sc.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := sc.client.Execution(ctx, sc.taskID(), execution)
	if err != nil {
		return "error: " + err.Error()
	}
	return r.State
}

// toUncertain runs the task until the target has performed the operation,
// kills the panel before it learns of it, starts a new panel that does nothing
// on its own, and takes the operator's first resume decision, which is refused
// and records the action as uncertain.
func (sc *p17eScenario) toUncertain(cfg p17eChildConfig) (*p17ePanel, p17eSnap) {
	sc.t.Helper()
	release := sc.h.hold(sc.path)
	sc.t.Cleanup(release)
	p1 := sc.start("", "")
	sc.decide(p1, sc.waitApproval("pending"), true)
	sc.waitTargetReached()
	before := sc.snap()
	if before.Hits != 1 || before.Receipt != "started" || len(before.Admissions) != 1 || len(before.Approvals) != 1 {
		sc.t.Fatalf("state at the side-effect checkpoint: %s", before)
	}
	sc.kill(p1, "side effect done, not acknowledged", before)
	release()
	cfg.NoResume = true
	p2 := sc.recover(cfg)
	if v := sc.view(p2); !v.Held || !v.Paused || v.ResumeAvailable || v.Owner != "this_process" {
		sc.t.Fatalf("recovery view of the restarted panel: held=%v paused=%v resume=%v owner=%s", v.Held, v.Paused, v.ResumeAvailable, v.Owner)
	}
	if code, body := sc.operatorResume(p2, "first look after the restart"); code != 409 || !strings.Contains(body, "no completion") {
		sc.t.Fatalf("resume over an uncertain action: %d %s", code, body)
	}
	held := sc.snap()
	if held.Hits != 1 || held.callState("fixture_http_get") != "uncertain" || !held.Hold || !held.Paused || held.Receipt != "started" || held.MockCalls != before.MockCalls {
		sc.t.Fatalf("uncertain action was not held: %s", held)
	}
	return p2, before
}

// wantRetryCompleted waits for the goal to close and checks the whole chain:
// two target operations (the uncertain original and the one acknowledged
// retry), two executions with different identities, the original untouched.
func (sc *p17eScenario) wantRetryCompleted(p *p17ePanel, before p17eSnap, attempt db.ChatGPTPlanRetryAttempt) p17eSnap {
	sc.t.Helper()
	sc.waitFor("goal closure after the retry", 150*time.Second, func() bool { s := sc.snap(); return s.Goal == "met" && s.Status == "done" })
	time.Sleep(time.Second)
	s := sc.snap()
	if s.Hits != 2 || s.HTTPGetIssued != 1 || len(s.Approvals) != 2 || s.Dispatches != 2 || len(s.Admissions) != 2 || s.Sessions != 1 || s.Captures < 1 ||
		s.Findings != 1 || s.Bindings != 1 || !s.Lineage || s.Hold {
		sc.t.Fatalf("retried task did not finish with one retry execution and one verified chain: %s", s)
	}
	for _, a := range s.Approvals {
		if a.Status != "allowed" || a.By != "human" {
			sc.t.Fatalf("approvals: %s", s)
		}
	}
	original, retried := s.Admissions[0], s.Admissions[1]
	if original != before.Admissions[0] || retried == original {
		sc.t.Fatalf("executions: original %s, retry %s, before %s", original, retried, before.Admissions[0])
	}
	if got := sc.receipt(original); got != "started" {
		sc.t.Fatalf("original receipt is %s", got)
	}
	if got := sc.receipt(retried); got != "completed" {
		sc.t.Fatalf("retry receipt is %s", got)
	}
	final := sc.attempts()
	if len(final) != 1 || final[0].ID != attempt.ID || final[0].ExecutionID != retried || final[0].OriginalExecutionID != original || final[0].RetryCallState != db.PlanCallCompleted {
		sc.t.Fatalf("attempt after completion: %+v", final)
	}
	// The original call is still uncertain and its execution cannot be
	// started, cancelled or completed.
	ctx := sc.t.Context()
	if _, err := sc.client.StartExecution(ctx, sc.taskID(), original, sandbox.ExecRequest{Argv: []string{"true"}, Workdir: "/workspace", TimeoutMS: 1000}); err == nil {
		sc.t.Fatal("runner accepted a second start of the original execution")
	}
	if _, err := sc.client.CancelExecution(ctx, sc.taskID(), original); err == nil {
		sc.t.Fatal("runner relabelled the original execution as not executed")
	}
	if got := sc.receipt(original); got != "started" {
		sc.t.Fatalf("original receipt after replay attempts is %s", got)
	}
	var originalCall, originalIntent, retryIntent string
	var sessionOf, linked int
	if err := sc.h.pg.QueryRowContext(ctx, `SELECT c.state, o.state, r.state,
 (SELECT count(*) FROM chatgpt_plan_execution_sessions s WHERE s.execution_id=a.execution_id AND s.exclusive AND s.sealed),
 (SELECT count(*) FROM chatgpt_plan_action_calls ac WHERE ac.task_id=a.task_id AND ac.intent_id=a.retry_intent_id AND ac.tool_use_id=a.retry_tool_use_id AND ac.approval_id=$2)
 FROM chatgpt_plan_retry_attempts a
 JOIN chatgpt_plan_tool_calls c ON c.response_id=a.original_response_id AND c.tool_use_id=a.original_tool_use_id
 JOIN exploration_nodes o ON o.id=a.original_intent_id JOIN exploration_nodes r ON r.id=a.retry_intent_id
 WHERE a.id=$1`, attempt.ID, s.Approvals[1].ID).Scan(&originalCall, &originalIntent, &retryIntent, &sessionOf, &linked); err != nil {
		sc.t.Fatal(err)
	}
	if originalCall != db.PlanCallUncertain || originalIntent != "blocked" || retryIntent != "done" || sessionOf != 1 || linked != 1 {
		sc.t.Fatalf("lineage of the retry: original call %s, original intent %s, retry intent %s, sealed sessions %d, approval links %d", originalCall, originalIntent, retryIntent, sessionOf, linked)
	}
	var findingID int64
	if err := sc.h.pg.QueryRowContext(ctx, `SELECT id FROM findings WHERE task_id=$1`, sc.state().TaskID).Scan(&findingID); err != nil {
		sc.t.Fatal(err)
	}
	if err := sc.h.pg.SetFindingVerification(findingID, db.VerificationVerified, 3, "PHASE16_SYNTHETIC_PROOF"); err != nil {
		sc.t.Fatalf("complete lineage of the retried execution could not be stored as verified: %v", err)
	}
	sc.t.Logf("[%s] original execution %s (started, uncertain, not restartable); retry attempt %d execution %s (completed) in panel pid %d", sc.name, original, attempt.ID, retried, p.pid)
	return s
}

// wantRetryRefused waits for the approved retry to be refused at the dispatch
// gate: the task is held again for the stated reason and nothing ran.
func (sc *p17eScenario) wantRetryRefused(before p17eSnap, reason string) p17eSnap {
	sc.t.Helper()
	sc.waitFor("the retry to be refused ("+reason+")", 90*time.Second, func() bool {
		s := sc.snap()
		if !s.Hold || !s.Paused {
			return false
		}
		for _, b := range s.Blocks {
			if strings.Contains(b, "retry attempt") && strings.Contains(b, reason) {
				return true
			}
		}
		return false
	})
	time.Sleep(2 * time.Second)
	s := sc.snap()
	if s.Hits != 1 || len(s.Admissions) != 1 || s.Admissions[0] != before.Admissions[0] || s.Findings != 0 || s.HTTPGetIssued != 1 || sc.attempts()[0].ExecutionID != "" {
		sc.t.Fatalf("refused retry left a trace of execution: %s", s)
	}
	return s
}
