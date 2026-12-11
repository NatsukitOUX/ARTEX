package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
)

// countingRunner counts what a guarded dispatch asks of the runner.
type countingRunner struct {
	SandboxClient
	durable                 durableSandboxClient
	reserves, starts, reads atomic.Int64
}

func (c *countingRunner) ReserveExecution(ctx context.Context, task, key string, req sandbox.ExecRequest) (sandbox.ExecutionReceipt, error) {
	c.reserves.Add(1)
	return c.durable.ReserveExecution(ctx, task, key, req)
}
func (c *countingRunner) StartExecution(ctx context.Context, task, id string, req sandbox.ExecRequest) (sandbox.ExecResponse, error) {
	c.starts.Add(1)
	return c.durable.StartExecution(ctx, task, id, req)
}
func (c *countingRunner) Execution(ctx context.Context, task, id string) (sandbox.ExecutionReceipt, error) {
	c.reads.Add(1)
	return c.durable.Execution(ctx, task, id)
}

// TestPlanDispatchWithoutAJournaledCallFailsClosed covers the invalid
// continuation contexts of a guarded sandbox dispatch. None may panic, reach
// the runner's reserve or start, or consume an action-journal row; each leaves
// the task held with the reason recorded.
func TestPlanDispatchWithoutAJournaledCallFailsClosed(t *testing.T) {
	f := newPlanOpFixture(t)
	o := f.uncertain("ARTEX", "started")
	ctx := t.Context()
	digest := o.original().Retry.ReviewDigest
	if w := f.do("POST", o.path("/retry"), o.retryBody(digest, true, true), f.token); w.Code != 201 {
		t.Fatalf("retry decision: %d %s", w.Code, w.Body.String())
	}
	attempts, err := f.m.pg.ChatGPTPlanRetryAttempts(ctx, o.id)
	if err != nil || len(attempts) != 1 {
		t.Fatal(err, attempts)
	}
	a := attempts[0]
	runner := &countingRunner{SandboxClient: f.s.engine.sandboxClient, durable: f.s.engine.sandboxClient.(durableSandboxClient)}
	f.s.engine.sandboxClient = runner
	f.s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example"}}
	authReq := httptest.NewRequest("POST", "http://artex.local/p18a", nil)
	authReq.Header.Set("Authorization", "Bearer "+f.token)
	if _, err := f.s.guardedLocalPlanProviderForTaskFixture(authReq, o.run, o.id, "http://127.0.0.1:1/v1/responses", true); err != nil {
		t.Fatal(err)
	}

	release := func() {
		t.Helper()
		if _, err := f.m.pg.Exec(`DELETE FROM chatgpt_plan_recovery_holds WHERE task_id=$1`, o.id); err != nil {
			t.Fatal(err)
		}
	}
	blocks := func() int { return o.count(`SELECT count(*) FROM chatgpt_plan_recovery_blocks WHERE task_id=$1`) }
	// wantClosed: an error of the expected kind, the task held and paused, the
	// reason recorded, and no reserve, start, admission or journal row.
	wantClosed := func(name string, err error, kind error, before int) {
		t.Helper()
		if !errors.Is(err, kind) {
			t.Fatalf("%s: %v", name, err)
		}
		if n := o.count(`SELECT count(*) FROM chatgpt_plan_recovery_holds WHERE task_id=$1`); n != 1 {
			t.Fatalf("%s: task not held", name)
		}
		if blocks() != before+1 {
			t.Fatalf("%s: refusal not recorded", name)
		}
		if !f.s.engine.IsPaused(o.task.ID) {
			t.Fatalf("%s: task not paused", name)
		}
		if runner.reserves.Load() != 0 || runner.starts.Load() != 0 {
			t.Fatalf("%s: runner asked to reserve %d / start %d", name, runner.reserves.Load(), runner.starts.Load())
		}
		if n := o.count(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`); n != 1 {
			t.Fatalf("%s: %d admissions", name, n)
		}
		if n := o.count(`SELECT count(*) FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1`); n != 1 {
			t.Fatalf("%s: %d action-journal rows", name, n)
		}
	}
	runCtx := func(intent int64) context.Context {
		return f.s.engine.withTaskSandbox(agent.WithRunInfo(ctx, agent.RunInfo{TaskID: o.id, ExplorationID: o.task.ExpID, IntentID: intent}), o.task.ID)
	}
	run := func(intent int64) agent.RunInfo {
		return agent.RunInfo{TaskID: o.id, ExplorationID: o.task.ExpID, IntentID: intent}
	}

	// Through the executor, as a tool body outside the journal would arrive.
	for name, c := range map[string]context.Context{
		"retry intent, no call":            runCtx(a.RetryIntentID),
		"retry intent, typed nil call":     agent.WithContinuationCall(runCtx(a.RetryIntentID), nil),
		"retry intent, tool-use id only":   agent.WithSandboxToolUse(runCtx(a.RetryIntentID), a.RetryToolUseID),
		"original intent, no call":         runCtx(o.intent),
		"planner (no intent), no call":     runCtx(0),
		"intent of no such node, no call":  runCtx(o.intent + 100000),
		"cancelled-free background, no id": agent.WithSandboxToolUse(runCtx(a.RetryIntentID), ""),
	} {
		release()
		before := blocks()
		_, err := agent.ExecInSandbox(c, []string{"true"}, "", 1000, nil)
		wantClosed(name, err, db.ErrChatGPTPlanActionReconciliation, before)
	}

	// Straight into the dispatch, past the journal step.
	release()
	before := blocks()
	_, err = f.s.engine.dispatchGuardedSandbox(runCtx(a.RetryIntentID), f.m.pg, o.task.ID, run(a.RetryIntentID), planOpRequest)
	wantClosed("dispatch, no call", err, db.ErrChatGPTPlanActionReconciliation, before)

	release()
	before = blocks()
	_, err = f.s.engine.dispatchRetryAttempt(ctx, f.m.pg, runner, o.id, o.task.ID, run(a.RetryIntentID), planOpRequest, planActionKey(a.RetryIntentID), a.RequestDigest, &a, nil)
	wantClosed("retry gate, nil call", err, db.ErrChatGPTPlanActionReconciliation, before)

	release()
	before = blocks()
	_, err = f.s.engine.dispatchRetryAttempt(ctx, f.m.pg, runner, o.id, o.task.ID, run(a.RetryIntentID), planOpRequest, planActionKey(a.RetryIntentID), a.RequestDigest, nil,
		&agent.ContinuationCall{ToolUseID: a.RetryToolUseID, IntentID: a.RetryIntentID})
	wantClosed("retry gate, nil attempt", err, db.ErrChatGPTPlanActionReconciliation, before)

	// A call that exists but is not the re-issued call. The gate blocks through
	// the call; the tool wrapper is what then records and holds, so here the
	// call's own state is checked.
	session := agent.WorkerSessionID(o.task.ExpID, a.RetryIntentID)
	for name, tc := range map[string]struct {
		call    *agent.ContinuationCall
		toolUse string
		run     agent.RunInfo
		digest  string
	}{
		"another tool-use id on the call": {&agent.ContinuationCall{SessionID: session, ToolUseID: "call_1", IntentID: a.RetryIntentID}, a.RetryToolUseID, run(a.RetryIntentID), a.RequestDigest},
		"another tool-use id on the tool": {&agent.ContinuationCall{SessionID: session, ToolUseID: a.RetryToolUseID, IntentID: a.RetryIntentID}, "call_1", run(a.RetryIntentID), a.RequestDigest},
		"no tool-use id on the tool":      {&agent.ContinuationCall{SessionID: session, ToolUseID: a.RetryToolUseID, IntentID: a.RetryIntentID}, "", run(a.RetryIntentID), a.RequestDigest},
		"call of the original intent":     {&agent.ContinuationCall{SessionID: session, ToolUseID: a.RetryToolUseID, IntentID: o.intent}, a.RetryToolUseID, run(a.RetryIntentID), a.RequestDigest},
		"run of the original intent":      {&agent.ContinuationCall{SessionID: session, ToolUseID: a.RetryToolUseID, IntentID: a.RetryIntentID}, a.RetryToolUseID, run(o.intent), a.RequestDigest},
		"empty call":                      {&agent.ContinuationCall{}, a.RetryToolUseID, run(a.RetryIntentID), a.RequestDigest},
		"another request":                 {&agent.ContinuationCall{SessionID: session, ToolUseID: a.RetryToolUseID, IntentID: a.RetryIntentID}, a.RetryToolUseID, run(a.RetryIntentID), strings.Repeat("0", 64)},
	} {
		_, err := f.s.engine.dispatchRetryAttempt(agent.WithSandboxToolUse(ctx, tc.toolUse), f.m.pg, runner, o.id, o.task.ID, tc.run, planOpRequest, planActionKey(a.RetryIntentID), tc.digest, &a, tc.call)
		class, reason, blocked := tc.call.Blocked()
		if !errors.Is(err, db.ErrChatGPTPlanRetryBlocked) || !blocked || class != "unavailable" || !strings.Contains(reason, "retry attempt") {
			t.Fatalf("%s: err=%v blocked=%v class=%s reason=%s", name, err, blocked, class, reason)
		}
		if runner.reserves.Load() != 0 || runner.starts.Load() != 0 {
			t.Fatalf("%s: runner asked to reserve or start", name)
		}
	}
	// The valid call is refused too, later: the re-issued call was never
	// journaled or approved here. It gets as far as the reservation and no
	// further; nothing starts.
	valid := &agent.ContinuationCall{SessionID: session, ToolUseID: a.RetryToolUseID, IntentID: a.RetryIntentID}
	_, err = f.s.engine.dispatchRetryAttempt(agent.WithSandboxToolUse(ctx, a.RetryToolUseID), f.m.pg, runner, o.id, o.task.ID, run(a.RetryIntentID), planOpRequest, planActionKey(a.RetryIntentID), a.RequestDigest, &a, valid)
	if _, _, blocked := valid.Blocked(); !errors.Is(err, db.ErrChatGPTPlanRetryBlocked) || !blocked || runner.starts.Load() != 0 {
		t.Fatalf("unapproved, unjournaled re-issued call: err=%v blocked=%v starts=%d", err, blocked, runner.starts.Load())
	}
	if after, err := f.m.pg.ChatGPTPlanRetryAttempts(ctx, o.id); err != nil || len(after) != 1 || after[0].ExecutionID != "" {
		t.Fatalf("attempt after refusals: %+v %v", after, err)
	}
	if receipt, err := f.ledger.Get(ctx, o.task.ID, o.exec); err != nil || receipt.State != "started" {
		t.Fatalf("original receipt: %+v %v", receipt, err)
	}
	// A nil call never panics on its own methods either.
	var none *agent.ContinuationCall
	none.Block("", "uncertain", "x")
	if _, _, blocked := none.Blocked(); blocked {
		t.Fatal("nil call reports blocked")
	}
}
