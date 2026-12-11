package db

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func planStoreCall(t *testing.T, d *DB, taskID int64, session, id, tool, input string) int64 {
	t.Helper()
	msg := []byte(`{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"` + tool + `","input":` + input + `}]}`)
	rid, err := d.StoreChatGPTPlanModelResponse(t.Context(), taskID, session, uuid.New(), msg, "tool_use", []ChatGPTPlanToolCall{{ToolUseID: id, ToolName: tool, Input: input}})
	if err != nil {
		t.Fatal(err)
	}
	return rid
}

func TestPlanContinuationStoresOneOpenResponseAndReplaysResults(t *testing.T) {
	d, task, intent, _, _ := planActionFixture(t)
	ctx := t.Context()
	const session = "exp-worker"
	rid := planStoreCall(t, d, task.ID, session, "call_1", "Bash", `{"command":"id"}`)
	// A second response for the same conversation cannot be stored while the
	// first one is unanswered.
	if _, err := d.StoreChatGPTPlanModelResponse(ctx, task.ID, session, uuid.New(), []byte(`{"role":"assistant"}`), "tool_use", []ChatGPTPlanToolCall{{ToolUseID: "call_2", ToolName: "Bash", Input: `{}`}}); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("second open response: %v", err)
	}
	open, err := d.OpenChatGPTPlanModelResponse(ctx, task.ID, session)
	if err != nil || open == nil || open.ID != rid || len(open.Calls) != 1 || open.Calls[0].State != PlanCallReceived || open.Calls[0].Input != `{"command":"id"}` {
		t.Fatalf("stored response: %+v %v", open, err)
	}
	// The call is entered only with the stored tool and arguments.
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "Bash", []byte(`{"command":"rm"}`), intent); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("changed arguments: %v", err)
	}
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "Write", []byte(`{"command":"id"}`), intent); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("changed tool: %v", err)
	}
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "unknown", "Bash", []byte(`{"command":"id"}`), intent); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("unknown call: %v", err)
	}
	c, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "Bash", []byte(`{"command":"id"}`), intent)
	if err != nil || c.Attempts != 1 || c.IntentID != intent {
		t.Fatalf("begin: %+v %v", c, err)
	}
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "Bash", []byte(`{"command":"id"}`), intent+1); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("other intent: %v", err)
	}
	if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_1", []byte(`{"content":"uid=0"}`), false); err != nil {
		t.Fatal(err)
	}
	if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_1", []byte(`{"content":"other"}`), false); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("second result: %v", err)
	}
	again, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "Bash", []byte(`{"command":"id"}`), intent)
	if err != nil || again.State != PlanCallCompleted || again.Attempts != 1 || string(again.Result) != `{"content": "uid=0"}` {
		t.Fatalf("completed call was not returned as stored: %+v %v", again, err)
	}
	// The stored record cannot be rewritten or moved backwards.
	for _, stmt := range []string{
		`UPDATE chatgpt_plan_tool_calls SET state='executing' WHERE response_id=$1`,
		`UPDATE chatgpt_plan_tool_calls SET state='received' WHERE response_id=$1`,
		`UPDATE chatgpt_plan_tool_calls SET input='{}' WHERE response_id=$1`,
		`UPDATE chatgpt_plan_tool_calls SET result='{"content":"forged"}' WHERE response_id=$1`,
		`UPDATE chatgpt_plan_tool_calls SET dispatched=true WHERE response_id=$1`,
		`UPDATE chatgpt_plan_model_responses SET message='{}' WHERE id=$1`,
		`UPDATE chatgpt_plan_model_responses SET actor_subject='other' WHERE id=$1`,
	} {
		if _, err := d.Exec(stmt, rid); err == nil {
			t.Fatalf("accepted: %s", stmt)
		}
	}
	if err := d.CloseChatGPTPlanModelResponse(ctx, rid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_model_responses SET state='open' WHERE id=$1`, rid); err == nil {
		t.Fatal("closed response reopened")
	}
	if open, err := d.OpenChatGPTPlanModelResponse(ctx, task.ID, session); err != nil || open != nil {
		t.Fatalf("response still open: %+v %v", open, err)
	}
	// The same tool-use id in a later response is a different call.
	planStoreCall(t, d, task.ID, session, "call_1", "Bash", `{"command":"id"}`)
	fresh, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "Bash", []byte(`{"command":"id"}`), intent)
	if err != nil || fresh.State != PlanCallReceived || fresh.Attempts != 1 || len(fresh.Result) != 0 {
		t.Fatalf("later response inherited an earlier call: %+v %v", fresh, err)
	}
}

func TestPlanContinuationUncertainIsTerminalAndHolds(t *testing.T) {
	d, task, intent, _, _ := planActionFixture(t)
	ctx := t.Context()
	const session = "exp-worker"
	rid := planStoreCall(t, d, task.ID, session, "call_1", "http", `{}`)
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "http", []byte(`{}`), intent); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkChatGPTPlanToolCallUncertain(ctx, task.ID, session, "call_1", "no receipt"); err != nil {
		t.Fatal(err)
	}
	c, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "http", []byte(`{}`), intent)
	if err != nil || c.State != PlanCallUncertain || c.Attempts != 1 {
		t.Fatalf("uncertain call was entered again: %+v %v", c, err)
	}
	if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_1", []byte(`{}`), false); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("uncertain call completed: %v", err)
	}
	for _, state := range []string{"received", "executing", "completed"} {
		if _, err := d.Exec(`UPDATE chatgpt_plan_tool_calls SET state=$2 WHERE response_id=$1`, rid, state); err == nil {
			t.Fatalf("uncertain call moved to %s", state)
		}
	}
	if err := d.CloseChatGPTPlanModelResponse(ctx, rid); err == nil {
		if open, _ := d.OpenChatGPTPlanModelResponse(ctx, task.ID, session); open == nil {
			t.Fatal("response with an uncertain call was closed")
		}
	}
	if err := d.RecordChatGPTPlanRecoveryBlock(ctx, task.ID, intent, "call_1", "", "uncertain", "no receipt"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_recovery_blocks SET reason='edited' WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("recovery block rewritten")
	}
	if err := d.HoldChatGPTPlanTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	// A held task stores no further model response.
	if _, err := d.StoreChatGPTPlanModelResponse(ctx, task.ID, "other", uuid.New(), []byte(`{"role":"assistant"}`), "tool_use", []ChatGPTPlanToolCall{{ToolUseID: "x", ToolName: "Bash", Input: `{}`}}); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("held task stored a response: %v", err)
	}
}

func TestPlanTaskClaimIsExclusiveAndFollowsConsent(t *testing.T) {
	d, task, intent, run, _ := planActionFixture(t)
	ctx := t.Context()
	if _, err := d.ClaimChatGPTPlanTask(ctx, task.ID, run, "other", 1, uuid.New(), "resume"); err == nil {
		t.Fatal("another account claimed the task")
	}
	if _, err := d.ClaimChatGPTPlanTask(ctx, task.ID, run, "ARTEX", 2, uuid.New(), "resume"); err == nil {
		t.Fatal("another login session claimed the task")
	}
	if _, err := d.ClaimChatGPTPlanTask(ctx, task.ID, uuid.New(), "ARTEX", 1, uuid.New(), "resume"); err == nil {
		t.Fatal("another run claimed the task")
	}
	// Many recovery workers race for one task: exactly one wins.
	const workers = 12
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []*ChatGPTPlanTaskClaim
	refused := 0
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := d.ClaimChatGPTPlanTask(ctx, task.ID, run, "ARTEX", 1, uuid.New(), "resume")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won = append(won, c)
			case errors.Is(err, ErrChatGPTPlanTaskClaimed):
				refused++
			default:
				t.Errorf("claim: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 || refused != workers-1 {
		t.Fatalf("claims won=%d refused=%d", len(won), refused)
	}
	claim := won[0]
	if owned, err := d.ChatGPTPlanTaskOwnedByLiveProcess(ctx, task.ID); err != nil || !owned {
		t.Fatalf("live claim not visible: %v %v", owned, err)
	}
	if err := claim.Alive(ctx); err != nil {
		t.Fatal(err)
	}
	// Each attempt under one claim keeps its own outcome.
	if err := claim.Decide(ctx, "blocked", "runner unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := claim.Decide(ctx, "resumed", "1 suspended tool call(s) reconciled"); err != nil {
		t.Fatal(err)
	}
	var outcomes string
	if err := d.QueryRow(`SELECT string_agg(outcome, ',' ORDER BY id) FROM chatgpt_plan_resume_claims WHERE task_id=$1`, task.ID).Scan(&outcomes); err != nil || outcomes != "blocked,resumed" {
		t.Fatalf("claim outcomes %q: %v", outcomes, err)
	}
	// A dispatched intent is claimable again only for the reconciled call of an
	// owned task without a hold.
	store := d.Exploration(task.ExplorationID)
	const session = "exp-worker"
	planStoreCall(t, d, task.ID, session, "call_1", "http", `{}`)
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "http", []byte(`{}`), intent); err != nil {
		t.Fatal(err)
	}
	if resumed, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, task.ID, task.ID, task.ExplorationID, intent, session, "call_1"); err != nil || resumed {
		t.Fatalf("first dispatch: %v %v", resumed, err)
	}
	// The same call cannot be dispatched again without a restart re-entering it.
	if _, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, task.ID, task.ID, task.ExplorationID, intent, session, "call_1"); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("second dispatch of a call entered once: %v", err)
	}
	if err := d.HoldChatGPTPlanTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	reopen := func() {
		t.Helper()
		if _, err := d.Exec(`UPDATE exploration_nodes SET state='open', unclaim_token=NULL WHERE id=$1`, intent); err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	if token, _ := store.ClaimIntentToken(intent, "worker"); token != "" {
		t.Fatal("dispatched intent of a held task was claimed")
	}
	if err := claim.ReleaseRecoveryHold(ctx); err != nil {
		t.Fatal(err)
	}
	if token, err := store.ClaimIntentToken(intent, "worker"); err != nil || token == "" {
		t.Fatalf("reconciled intent of the owned task was not claimable: %v", err)
	}
	// Re-entered by the new process, the call resumes its own dispatch; any
	// other call of the intent is refused.
	if c, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "http", []byte(`{}`), intent); err != nil || c.Attempts != 2 || !c.Dispatched {
		t.Fatalf("re-entry: %+v %v", c, err)
	}
	if resumed, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, task.ID, task.ID, task.ExplorationID, intent, session, "call_1"); err != nil || !resumed {
		t.Fatalf("resume of the dispatched call: %v %v", resumed, err)
	}
	if _, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, task.ID, task.ID, task.ExplorationID, intent, session, "call_other"); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("other call took over the dispatch: %v", err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("unlinked dispatch repeated: %v", err)
	}
	// Without a live owner the intent is unclaimable again.
	claim.Release()
	claim.Release()
	if owned, err := d.ChatGPTPlanTaskOwnedByLiveProcess(ctx, task.ID); err != nil || owned {
		t.Fatalf("released claim still held: %v %v", owned, err)
	}
	reopen()
	if token, _ := store.ClaimIntentToken(intent, "worker"); token != "" {
		t.Fatal("dispatched intent claimed without an owning process")
	}
	// Revoked consent ends claiming, and a claim that is already held cannot
	// release a hold.
	second, err := d.ClaimChatGPTPlanTask(ctx, task.ID, run, "ARTEX", 1, uuid.New(), "resume")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if err := d.HoldChatGPTPlanTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeChatGPTPlanRun(ctx, run, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	if err := second.ReleaseRecoveryHold(ctx); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("hold released after revocation: %v", err)
	}
	second.Release()
	if _, err := d.ClaimChatGPTPlanTask(ctx, task.ID, run, "ARTEX", 1, uuid.New(), "resume"); err == nil {
		t.Fatal("task claimed after revocation")
	}
	var claims int
	if err := d.QueryRow(`SELECT count(*) FROM chatgpt_plan_resume_claims WHERE task_id=$1 AND released_at IS NOT NULL`, task.ID).Scan(&claims); err != nil || claims != 3 {
		t.Fatalf("claim audit rows: %d %v", claims, err)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_resume_claims SET actor_subject='other' WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("claim audit rewritten")
	}
}

func TestPlanCallApprovalBelongsToTheSuspendedCall(t *testing.T) {
	d, task, intent, run, _ := planActionFixture(t)
	ctx := t.Context()
	const session = "exp-worker"
	input := `{"url":"http://192.0.2.1/"}`
	digest := PlanInputDigest([]byte(input))
	pending := func(toolUse, tool, dig, correlation string) int64 {
		t.Helper()
		var id int64
		if err := d.QueryRow(`INSERT INTO intercept_pending(task_id,tool_name,tool_input,reason,status,audit)
VALUES(($1::bigint)::text,$2,'{}','fixture','pending',jsonb_build_object('run_id',$3::text,'tool_use_id',$4::text,'input_digest',$5::text,'correlation',$6::text)) RETURNING id`,
			task.ID, tool, run.String(), toolUse, dig, correlation).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// A request raised before the response was stored is not this call's.
	pending("call_1", "http", digest, "exact")
	rid := planStoreCall(t, d, task.ID, session, "call_1", "http", input)
	if _, _, found, err := d.ChatGPTPlanCallApproval(ctx, task.ID, session, "call_1", "http", digest); err != nil || found {
		t.Fatalf("earlier request adopted: %v %v", found, err)
	}
	pending("call_1", "http", PlanInputDigest([]byte(`{}`)), "exact") // other arguments
	pending("call_1", "other", digest, "exact")                       // other tool
	pending("call_9", "http", digest, "exact")                        // other call
	pending("call_1", "http", digest, "inferred")                     // not exactly correlated
	// Records of automatic decisions on this very call are not its approval:
	// the target gate's scope grant, an allow rule, the model judge.
	for _, by := range []string{"system", "rule", "model"} {
		if _, err := d.Exec(`INSERT INTO intercept_pending(task_id,tool_name,tool_input,reason,status,decided_at,decision_source,decided_by,audit)
VALUES(($1::bigint)::text,'http','{}','automatic','allowed',now(),'target',$2,jsonb_build_object('run_id',$3::text,'tool_use_id','call_1','input_digest',$4::text,'correlation','exact'))`,
			task.ID, by, run.String(), digest); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, found, err := d.ChatGPTPlanCallApproval(ctx, task.ID, session, "call_1", "http", digest); err != nil || found {
		t.Fatalf("automatic decision adopted as the approval: %v %v", found, err)
	}
	want := pending("call_1", "http", digest, "exact")
	id, gotRun, found, err := d.ChatGPTPlanCallApproval(ctx, task.ID, session, "call_1", "http", digest)
	if err != nil || !found || id != want || gotRun != run.String() {
		t.Fatalf("approval lookup: %d %s %v %v", id, gotRun, found, err)
	}
	if _, _, found, _ := d.ChatGPTPlanCallApproval(ctx, task.ID, "other-session", "call_1", "http", digest); found {
		t.Fatal("another conversation adopted the request")
	}
	// Two matching requests are contradictory.
	pending("call_1", "http", digest, "exact")
	if _, _, _, err := d.ChatGPTPlanCallApproval(ctx, task.ID, session, "call_1", "http", digest); !errors.Is(err, ErrChatGPTPlanContinuation) {
		t.Fatalf("ambiguous approval: %v", err)
	}
	// Once the call is answered its request is no longer adoptable.
	if _, err := d.Exec(`DELETE FROM intercept_pending WHERE id>$1 AND task_id=($2::bigint)::text`, want, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.BeginChatGPTPlanToolCall(ctx, task.ID, session, "call_1", "http", []byte(input), intent); err != nil {
		t.Fatal(err)
	}
	if err := d.CompleteChatGPTPlanToolCall(ctx, task.ID, session, "call_1", []byte(`{}`), false); err != nil {
		t.Fatal(err)
	}
	if _, _, found, _ := d.ChatGPTPlanCallApproval(ctx, task.ID, session, "call_1", "http", digest); found {
		t.Fatal("completed call still adopts its request")
	}
	_ = rid
}
