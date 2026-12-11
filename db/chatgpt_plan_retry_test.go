package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

type retryFixture struct {
	d        *DB
	task     *Task
	intent   int64
	run      uuid.UUID
	response int64
	exec     string
	digest   string
}

const retrySession = "exp-worker-original"

// planUncertainAction leaves a guarded task exactly as recovery leaves it after
// an action of unknown outcome: stored call entered, journaled, admitted,
// marked uncertain, task held.
func planUncertainAction(t *testing.T) retryFixture {
	t.Helper()
	d, task, intent, run, _ := planActionFixture(t)
	ctx := t.Context()
	f := retryFixture{d: d, task: task, intent: intent, run: run, exec: uuid.NewString(), digest: strings.Repeat("a", 64)}
	f.response = planStoreCall(t, d, task.ID, retrySession, "call_1", "fixture_http_get", `{"url":"http://192.0.2.1/"}`)
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, retrySession, "call_1", "fixture_http_get", []byte(`{"url":"http://192.0.2.1/"}`), intent); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, task.ID, task.ID, task.ExplorationID, intent, retrySession, "call_1"); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, f.exec, f.digest, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkChatGPTPlanToolCallUncertain(ctx, task.ID, retrySession, "call_1", "the runner started the execution and recorded no completion"); err != nil {
		t.Fatal(err)
	}
	if err := d.HoldChatGPTPlanTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f retryFixture) request() ChatGPTPlanRetryRequest {
	return ChatGPTPlanRetryRequest{
		TaskID: f.task.ID, ResponseID: f.response, ToolUseID: "call_1", Actor: "ARTEX", SessionVersion: 1, Instance: uuid.New(),
		Justification: "target log shows no request", AcknowledgeDuplicateEffect: true, Consent: true, ReviewedDigest: strings.Repeat("e", 64),
		ObservedExecutionID: f.exec, ObservedReceiptState: "started",
		SessionID: func(exp, intent int64) string { return fmt.Sprintf("exp%d-worker-i%d", exp, intent) },
		Message: func(id, tool, input string) ([]byte, string, error) {
			return []byte(`{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"` + tool + `","input":` + input + `}]}`), "tool_use", nil
		},
	}
}

func (f retryFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.d.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// approve records a decided approval of a tool call the way the interceptor does.
func (f retryFixture) approve(t *testing.T, toolUse, inputDigest, decider string) int64 {
	t.Helper()
	id, err := f.d.CreateInterceptPending(0, 0, strconv.FormatInt(f.task.ID, 10), "worker", "fixture_http_get", []byte(`{"url":"http://192.0.2.1/"}`), "fixture approval",
		&InterceptAudit{RunID: "run-" + uuid.NewString(), ToolUseID: toolUse, Correlation: "exact", InputDigest: inputDigest})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
	if ok, err := f.d.ResolveInterceptBy(id, "allowed", "allow", "fixture decision", decider, "ARTEX", "local"); err != nil || !ok {
		t.Fatalf("resolve approval: %v %v", ok, err)
	}
	return id
}

func TestPlanRetryIsRefusedWhenOutcomeOrAuthorizationIsAmbiguous(t *testing.T) {
	f := planUncertainAction(t)
	ctx := t.Context()
	other := planUncertainAction(t)
	cases := map[string]func(*ChatGPTPlanRetryRequest){
		"no acknowledgement":     func(r *ChatGPTPlanRetryRequest) { r.AcknowledgeDuplicateEffect = false },
		"no consent":             func(r *ChatGPTPlanRetryRequest) { r.Consent = false },
		"no justification":       func(r *ChatGPTPlanRetryRequest) { r.Justification = "  " },
		"outcome not reviewed":   func(r *ChatGPTPlanRetryRequest) { r.ReviewedDigest = "" },
		"another actor":          func(r *ChatGPTPlanRetryRequest) { r.Actor = "someone-else" },
		"another login session":  func(r *ChatGPTPlanRetryRequest) { r.SessionVersion = 2 },
		"receipt of another run": func(r *ChatGPTPlanRetryRequest) { r.ObservedExecutionID = uuid.NewString() },
		"receipt not read":       func(r *ChatGPTPlanRetryRequest) { r.ObservedExecutionID = "" },
		"receipt completed":      func(r *ChatGPTPlanRetryRequest) { r.ObservedReceiptState = "completed" },
		"receipt reserved":       func(r *ChatGPTPlanRetryRequest) { r.ObservedReceiptState = "reserved" },
		"receipt unknown":        func(r *ChatGPTPlanRetryRequest) { r.ObservedReceiptState = "" },
		"call of another task":   func(r *ChatGPTPlanRetryRequest) { r.ResponseID = other.response },
		"task of another call":   func(r *ChatGPTPlanRetryRequest) { r.TaskID = other.task.ID },
		"unknown call":           func(r *ChatGPTPlanRetryRequest) { r.ToolUseID = "call_2" },
		"other task, its own call": func(r *ChatGPTPlanRetryRequest) {
			r.TaskID, r.ResponseID, r.Actor = other.task.ID, other.response, "someone-else"
		},
		"execution of another task": func(r *ChatGPTPlanRetryRequest) { r.ObservedExecutionID = other.exec },
	}
	for name, change := range cases {
		req := f.request()
		change(&req)
		if a, err := f.d.AuthorizeChatGPTPlanRetry(ctx, req); err == nil || a != nil {
			t.Fatalf("%s: retry authorized", name)
		}
	}
	// Not held: an action is retried only while its task is stopped.
	if _, err := f.d.Exec(`DELETE FROM chatgpt_plan_recovery_holds WHERE task_id=$1`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.AuthorizeChatGPTPlanRetry(ctx, f.request()); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("retry of a task that is not held: %v", err)
	}
	if err := f.d.HoldChatGPTPlanTask(ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	// An operator assessment that says the action completed contradicts a retry.
	if err := other.d.AssessChatGPTPlanAction(ctx, other.task.ID, other.intent, "ARTEX", 1, "confirmed_completed", "target log shows the request"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.d.AuthorizeChatGPTPlanRetry(ctx, other.request()); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("retry of an action assessed as completed: %v", err)
	}
	// Revoked consent.
	if err := f.d.RevokeChatGPTPlanRun(ctx, f.run, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.AuthorizeChatGPTPlanRetry(ctx, f.request()); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("retry with revoked consent: %v", err)
	}
	for _, fx := range []retryFixture{f, other} {
		if n := fx.count(t, `SELECT count(*) FROM chatgpt_plan_retry_attempts WHERE task_id=$1`, fx.task.ID); n != 0 {
			t.Fatalf("%d attempt(s) left by refused decisions", n)
		}
		if n := fx.count(t, `SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'`, fx.task.ExplorationID); n != 1 {
			t.Fatalf("%d intents after refused decisions", n)
		}
	}
}

func TestPlanRetryCreatesOneLinkedAttemptAndPreservesTheOriginal(t *testing.T) {
	f := planUncertainAction(t)
	d, ctx := f.d, t.Context()
	claim, err := d.ClaimChatGPTPlanTask(ctx, f.task.ID, f.run, "ARTEX", 1, uuid.New(), "resume")
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Release()
	if err := claim.ReleaseRecoveryHold(ctx); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("hold released over an uncertain action: %v", err)
	}

	// Concurrent operator decisions: exactly one attempt.
	const clicks = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []*ChatGPTPlanRetryAttempt
	exists := 0
	for range clicks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := d.AuthorizeChatGPTPlanRetry(context.Background(), f.request())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won = append(won, a)
			case errors.Is(err, ErrChatGPTPlanRetryExists) && a != nil:
				exists++
			default:
				t.Errorf("concurrent decision: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 || exists != clicks-1 {
		t.Fatalf("%d attempts created, %d refused as existing", len(won), exists)
	}
	a := won[0]
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_retry_attempts WHERE task_id=$1`, f.task.ID); n != 1 {
		t.Fatalf("%d attempt rows", n)
	}
	if n := f.count(t, `SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'`, f.task.ExplorationID); n != 2 {
		t.Fatalf("%d intents", n)
	}
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND decision='retry' AND outcome='accepted' AND attempt_id=$2 AND actor_subject='ARTEX'`, f.task.ID, a.ID); n != 1 {
		t.Fatalf("%d accepted decision records", n)
	}
	if a.OriginalIntentID != f.intent || a.OriginalExecutionID != f.exec || a.RetryIntentID == f.intent || a.RetryToolUseID == "call_1" ||
		a.ExecutionID != "" || a.RequestDigest != f.digest || a.OriginalReceiptState != "started" || a.RetryCallState != PlanCallReceived {
		t.Fatalf("attempt: %+v", a)
	}

	// The original action is exactly as it was.
	var state, reason, responseState, intentState, exec, digest string
	if err := d.QueryRowContext(ctx, `SELECT c.state,c.reason,r.state,n.state,a.execution_id::text,a.request_digest
 FROM chatgpt_plan_tool_calls c JOIN chatgpt_plan_model_responses r ON r.id=c.response_id
 JOIN exploration_nodes n ON n.id=c.intent_id JOIN chatgpt_plan_runner_admissions a ON a.task_id=c.task_id AND a.intent_id=c.intent_id
 WHERE c.response_id=$1 AND c.tool_use_id='call_1'`, f.response).Scan(&state, &reason, &responseState, &intentState, &exec, &digest); err != nil {
		t.Fatal(err)
	}
	if state != PlanCallUncertain || !strings.Contains(reason, "no completion") || responseState != "closed" || intentState != "blocked" || exec != f.exec || digest != f.digest {
		t.Fatalf("original changed: call=%s reason=%q response=%s intent=%s exec=%s", state, reason, responseState, intentState, exec)
	}
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1 AND intent_id=$2`, f.task.ID, f.intent); n != 1 {
		t.Fatal("original journal row is gone")
	}
	for _, stmt := range []string{
		`UPDATE chatgpt_plan_tool_calls SET state='received' WHERE response_id=$1`,
		`UPDATE chatgpt_plan_tool_calls SET state='executing' WHERE response_id=$1`,
		`UPDATE chatgpt_plan_tool_calls SET state='completed', result='{}', result_is_error=false WHERE response_id=$1`,
		`UPDATE chatgpt_plan_model_responses SET state='open' WHERE id=$1`,
		`UPDATE chatgpt_plan_retry_attempts SET justification='other' WHERE original_response_id=$1`,
		`UPDATE chatgpt_plan_retry_attempts SET original_receipt_state='not_executed' WHERE original_response_id=$1`,
		`UPDATE chatgpt_plan_retry_attempts SET expires_at=now()+interval '1 year' WHERE original_response_id=$1`,
		`UPDATE chatgpt_plan_retry_attempts SET execution_id=original_execution_id, admitted_at=now() WHERE original_response_id=$1`,
		`DELETE FROM chatgpt_plan_retry_attempts WHERE original_response_id=$1`,
		`UPDATE chatgpt_plan_operator_decisions SET outcome='refused' WHERE response_id=$1`,
	} {
		if _, err := d.Exec(stmt, f.response); err == nil {
			t.Fatalf("accepted: %s", stmt)
		}
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_runner_admissions SET execution_id=$2 WHERE task_id=$1`, f.task.ID, uuid.New()); err == nil {
		t.Fatal("original admission rewritten")
	}

	// Authorising ran nothing and released nothing.
	if held, err := d.ChatGPTPlanTaskHeld(ctx, f.task.ID); err != nil || !held {
		t.Fatalf("hold after authorization: %v %v", held, err)
	}
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, f.task.ID); n != 1 {
		t.Fatalf("%d admissions after authorization", n)
	}
	session := fmt.Sprintf("exp%d-worker-i%d", f.task.ExplorationID, a.RetryIntentID)
	open, err := d.OpenChatGPTPlanModelResponse(ctx, f.task.ID, session)
	if err != nil || open == nil || open.ID != a.RetryResponseID || len(open.Calls) != 1 || open.Calls[0].ToolUseID != a.RetryToolUseID ||
		open.Calls[0].State != PlanCallReceived || open.Calls[0].Input != `{"url":"http://192.0.2.1/"}` || open.Calls[0].ToolName != "fixture_http_get" {
		t.Fatalf("re-issued call: %+v %v", open, err)
	}

	// The superseded call no longer keeps the task held; the new intent runs
	// through the ordinary gates.
	if err := claim.ReleaseRecoveryHold(ctx); err != nil {
		t.Fatalf("hold not released after the retry decision: %v", err)
	}
	store := d.Exploration(f.task.ExplorationID)
	if token, err := store.ClaimIntentToken(f.intent, "worker"); err != nil || token != "" {
		t.Fatalf("superseded intent was claimed again: %q %v", token, err)
	}
	if token, err := store.ClaimIntentToken(a.RetryIntentID, "worker"); err != nil || token == "" {
		t.Fatalf("retry intent not claimable: %q %v", token, err)
	}
	input := []byte(`{"url":"http://192.0.2.1/"}`)
	if _, err := d.BeginChatGPTPlanToolCall(ctx, f.task.ID, session, a.RetryToolUseID, "fixture_http_get", input, a.RetryIntentID); err != nil {
		t.Fatal(err)
	}
	bind := func(exec, digest string, version int64, toolUse string) error {
		return d.BindChatGPTPlanRetryAdmission(ctx, f.task.ID, a.RetryIntentID, exec, digest, version, toolUse)
	}
	newExec := uuid.NewString()
	// Before the journal row of the re-issued call exists.
	if err := bind(newExec, f.digest, 1, a.RetryToolUseID); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("admitted before dispatch: %v", err)
	}
	if resumed, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, f.task.ID, f.task.ID, f.task.ExplorationID, a.RetryIntentID, session, a.RetryToolUseID); err != nil || resumed {
		t.Fatalf("journal of the retry intent: %v %v", resumed, err)
	}
	// No approval of the re-issued call yet; the original call's approval, an
	// approval decided by a rule, and one for other arguments do not count.
	f.approve(t, "call_1", open.Calls[0].InputDigest, "human")
	if err := bind(newExec, f.digest, 1, a.RetryToolUseID); !errors.Is(err, ErrChatGPTPlanRetryBlocked) || !strings.Contains(err.Error(), "human approval") {
		t.Fatalf("admitted without approval: %v", err)
	}
	ruleApproval := f.approve(t, a.RetryToolUseID, open.Calls[0].InputDigest, "rule")
	if err := bind(newExec, f.digest, 1, a.RetryToolUseID); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("admitted on a rule decision: %v", err)
	}
	if _, err := d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, ruleApproval); err != nil {
		t.Fatal(err)
	}
	approval := f.approve(t, a.RetryToolUseID, open.Calls[0].InputDigest, "human")
	refusals := map[string]error{
		"changed request or scope": bind(newExec, strings.Repeat("b", 64), 1, a.RetryToolUseID),
		"another login session":    bind(newExec, f.digest, 2, a.RetryToolUseID),
		"another call":             bind(newExec, f.digest, 1, "call_1"),
		"the original execution":   bind(f.exec, f.digest, 1, a.RetryToolUseID),
		"another task's intent":    d.BindChatGPTPlanRetryAdmission(ctx, f.task.ID, f.intent, newExec, f.digest, 1, a.RetryToolUseID),
	}
	for name, err := range refusals {
		if !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A lapsed attempt. The row is immutable, so the test moves its expiry
	// with the guard off and puts it back.
	lapse := func(interval string) {
		t.Helper()
		for _, q := range []string{
			`ALTER TABLE chatgpt_plan_retry_attempts DISABLE TRIGGER USER`,
			`UPDATE chatgpt_plan_retry_attempts SET expires_at=now()+interval '` + interval + `' WHERE id=` + strconv.FormatInt(a.ID, 10),
			`ALTER TABLE chatgpt_plan_retry_attempts ENABLE TRIGGER USER`,
		} {
			if _, err := d.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	lapse("-1 second")
	if err := bind(newExec, f.digest, 1, a.RetryToolUseID); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("lapsed attempt admitted: %v", err)
	}
	lapse("1 hour")
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, f.task.ID); n != 1 {
		t.Fatalf("%d admissions after refused binds", n)
	}
	if err := bind(newExec, f.digest, 1, a.RetryToolUseID); err != nil {
		t.Fatalf("retry admission: %v", err)
	}
	if err := bind(uuid.NewString(), f.digest, 1, a.RetryToolUseID); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("second execution admitted for one attempt: %v", err)
	}
	after, err := d.ChatGPTPlanRetryAttemptForIntent(ctx, f.task.ID, a.RetryIntentID)
	if err != nil || after == nil || after.ExecutionID != newExec || after.ExecutionID == after.OriginalExecutionID || after.AdmittedAt == nil {
		t.Fatalf("attempt after admission: %+v %v", after, err)
	}
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_action_calls WHERE task_id=$1 AND intent_id=$2 AND tool_use_id=$3 AND approval_id=$4`, f.task.ID, a.RetryIntentID, a.RetryToolUseID, approval); n != 1 {
		t.Fatal("retry admission is not linked to its human approval")
	}
	if n := f.count(t, `SELECT count(DISTINCT execution_id) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, f.task.ID); n != 2 {
		t.Fatalf("%d distinct executions", n)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_retry_attempts SET execution_id=$2 WHERE id=$1`, a.ID, uuid.New()); err == nil {
		t.Fatal("admitted attempt re-pointed at another execution")
	}
	// A second decision on the same original action still creates nothing.
	if again, err := d.AuthorizeChatGPTPlanRetry(ctx, f.request()); !errors.Is(err, ErrChatGPTPlanRetryExists) || again == nil || again.ID != a.ID {
		t.Fatalf("repeated decision: %+v %v", again, err)
	}
}

func TestPlanRetryAdmissionFollowsConsent(t *testing.T) {
	f := planUncertainAction(t)
	d, ctx := f.d, t.Context()
	a, err := d.AuthorizeChatGPTPlanRetry(ctx, f.request())
	if err != nil {
		t.Fatal(err)
	}
	claim, err := d.ClaimChatGPTPlanTask(ctx, f.task.ID, f.run, "ARTEX", 1, uuid.New(), "resume")
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Release()
	if err := claim.ReleaseRecoveryHold(ctx); err != nil {
		t.Fatal(err)
	}
	session := fmt.Sprintf("exp%d-worker-i%d", f.task.ExplorationID, a.RetryIntentID)
	if token, err := d.Exploration(f.task.ExplorationID).ClaimIntentToken(a.RetryIntentID, "worker"); err != nil || token == "" {
		t.Fatal(err)
	}
	input := []byte(`{"url":"http://192.0.2.1/"}`)
	if _, err := d.BeginChatGPTPlanToolCall(ctx, f.task.ID, session, a.RetryToolUseID, "fixture_http_get", input, a.RetryIntentID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, f.task.ID, f.task.ID, f.task.ExplorationID, a.RetryIntentID, session, a.RetryToolUseID); err != nil {
		t.Fatal(err)
	}
	f.approve(t, a.RetryToolUseID, PlanInputDigest(input), "human")
	// Consent revoked after the retry decision and the approval.
	if err := d.RevokeChatGPTPlanRun(ctx, f.run, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRetryAdmission(ctx, f.task.ID, a.RetryIntentID, uuid.NewString(), f.digest, 1, a.RetryToolUseID); !errors.Is(err, ErrChatGPTPlanRetryBlocked) {
		t.Fatalf("retry admitted after consent was revoked: %v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, f.task.ID); n != 1 {
		t.Fatalf("%d admissions", n)
	}
	if n := f.count(t, `SELECT count(*) FROM chatgpt_plan_action_calls WHERE task_id=$1 AND intent_id=$2`, f.task.ID, a.RetryIntentID); n != 0 {
		t.Fatal("approval link written by a refused admission")
	}
}
