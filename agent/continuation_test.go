package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

// planCountingProvider answers every request with one tool call and counts them.
type planCountingProvider struct {
	asked int
	text  bool
}

func (p *planCountingProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.asked++
	if p.text {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "done"}}}, "end_turn", llm.Usage{InputTokens: 3}, nil
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "call_1", Name: "effect", Input: json.RawMessage(`{"n":1}`)}}}, "tool_use", llm.Usage{InputTokens: 7}, nil
}

func (p *planCountingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("not used"))
	}
}

type continuationFixture struct {
	d      *db.DB
	task   *db.Task
	intent int64
	run    uuid.UUID
	blocks []string
	runs   int
	tool   actool.CoreTool
}

func (f *continuationFixture) process(t *testing.T, replaySafe bool) (*Continuation, context.Context) {
	t.Helper()
	instance := uuid.New()
	claim, err := f.d.ClaimChatGPTPlanTask(t.Context(), f.task.ID, f.run, "ARTEX", 1, instance, "resume")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claim.Release)
	c := &Continuation{TaskID: f.task.ID, Instance: instance, DB: f.d, Claim: claim,
		ReplaySafe: func(string) bool { return replaySafe },
		Block: func(_ int64, toolUseID, _, classification, reason string) {
			f.blocks = append(f.blocks, toolUseID+":"+classification)
		}}
	ctx := WithRunInfo(transcript.WithSessionID(t.Context(), "exp-worker"), RunInfo{TaskID: f.task.ID, ExplorationID: f.task.ExplorationID, IntentID: f.intent})
	return c, ctx
}

func newContinuationFixture(t *testing.T) *continuationFixture {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ensureTestSecrets(t, d) // the credential is sealed at rest
	ctx := context.Background()
	cred := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_p17e_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := d.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID) })
	profile := &db.ChatGPTPlanModelProfile{Name: "p17e-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture"}
	if err := d.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	task, err := d.CreateTaskWithOptions("p17e", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID) })
	f := &continuationFixture{d: d, task: task, run: uuid.New()}
	if err := d.AuthorizeChatGPTPlanRun(ctx, f.run, "ARTEX", 1, profile.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunToTask(ctx, f.run, task.ID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	if f.intent, err = d.Exploration(task.ExplorationID).AddIntent(map[string]any{"summary": "synthetic"}, 1, nil, "fixture"); err != nil {
		t.Fatal(err)
	}
	f.tool = actool.Build(actool.Spec{Name: "effect", Description: "counts its runs", Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			f.runs++
			return actool.Result{Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "ran"}}}, nil
		}})
	return f
}

func answered(id string) llm.CompletionRequest {
	return llm.CompletionRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: id}}}}}
}

// A stored response is handed back, without asking the model, until every one
// of its calls has a recorded result; a completed call is answered from the
// record and its body does not run again.
func TestContinuationReplaysStoredResponseAndResult(t *testing.T) {
	f := newContinuationFixture(t)
	model := &planCountingProvider{}
	c1, ctx := f.process(t, false)
	p1 := c1.Provider(model)
	msg, stop, usage, err := p1.Complete(ctx, llm.CompletionRequest{})
	if err != nil || stop != "tool_use" || usage.InputTokens != 7 || len(msg.ToolUses()) != 1 {
		t.Fatalf("first response: %+v %s %v", msg, stop, err)
	}
	// Asked again before the call has a result (a restart): no model request.
	again, _, usage, err := p1.Complete(ctx, llm.CompletionRequest{})
	if err != nil || model.asked != 1 || usage != (llm.Usage{}) || again.ToolUses()[0].ID != "call_1" || string(again.ToolUses()[0].Input) != `{"n":1}` {
		t.Fatalf("replay asked the model (%d) or changed the call: %+v %v", model.asked, again, err)
	}
	wrapped := c1.wrapTools([]actool.CoreTool{f.tool})[0]
	tc := &actool.ToolContext{ToolUseID: "call_1"}
	// Different arguments for the stored call are refused without running.
	if res, err := wrapped.Call(ctx, json.RawMessage(`{"n":2}`), tc); err != nil || !res.IsError || f.runs != 0 {
		t.Fatalf("changed arguments ran: %+v %v runs=%d", res, err, f.runs)
	}
	if res, err := wrapped.Call(ctx, json.RawMessage(`{"n":1}`), &actool.ToolContext{}); err != nil || !res.IsError || f.runs != 0 {
		t.Fatalf("call without identity ran: %+v %v", res, err)
	}
	res, err := wrapped.Call(ctx, json.RawMessage(`{"n":1}`), tc)
	if err != nil || res.IsError || f.runs != 1 {
		t.Fatalf("call: %+v %v runs=%d", res, err, f.runs)
	}
	// A second process takes over before the result reached the model.
	c1.Claim.Release()
	c2, ctx2 := f.process(t, false)
	p2 := c2.Provider(model)
	if _, _, _, err := p2.Complete(ctx2, llm.CompletionRequest{}); err != nil || model.asked != 1 {
		t.Fatalf("second process asked the model (%d): %v", model.asked, err)
	}
	res, err = c2.wrapTools([]actool.CoreTool{f.tool})[0].Call(ctx2, json.RawMessage(`{"n":1}`), tc)
	if err != nil || f.runs != 1 || len(res.Content) != 1 || res.Content[0].Text != "ran" {
		t.Fatalf("completed call ran again or lost its result: %+v %v runs=%d", res, err, f.runs)
	}
	// The former owner can do nothing more.
	if _, _, _, err := p1.Complete(ctx, llm.CompletionRequest{}); err == nil {
		t.Fatal("released process still drives the task")
	}
	if res, _ := wrapped.Call(ctx, json.RawMessage(`{"n":1}`), tc); !res.IsError {
		t.Fatal("released process still runs tools")
	}
	// With the result in the conversation the model is asked again.
	model.text = true
	if _, stop, _, err := p2.Complete(ctx2, answered("call_1")); err != nil || stop != "end_turn" || model.asked != 2 {
		t.Fatalf("next turn: %s %v asked=%d", stop, err, model.asked)
	}
	if open, err := f.d.OpenChatGPTPlanModelResponse(t.Context(), f.task.ID, "exp-worker"); err != nil || open != nil {
		t.Fatalf("answered response left open: %+v %v", open, err)
	}
	if len(f.blocks) != 0 {
		t.Fatalf("blocks: %v", f.blocks)
	}
}

// A body that an earlier process entered and that recorded no result is not
// entered again unless the tool is known to be safe to repeat.
func TestContinuationHoldsEnteredCallOfUnknownOutcome(t *testing.T) {
	for _, safe := range []bool{false, true} {
		f := newContinuationFixture(t)
		model := &planCountingProvider{}
		c1, ctx := f.process(t, safe)
		if _, _, _, err := c1.Provider(model).Complete(ctx, llm.CompletionRequest{}); err != nil {
			t.Fatal(err)
		}
		// The first process enters the body and dies before recording anything.
		if _, err := f.d.BeginChatGPTPlanToolCall(t.Context(), f.task.ID, "exp-worker", "call_1", "effect", []byte(`{"n":1}`), f.intent); err != nil {
			t.Fatal(err)
		}
		c1.Claim.Release()
		c2, ctx2 := f.process(t, safe)
		_, err := c2.wrapTools([]actool.CoreTool{f.tool})[0].Call(ctx2, json.RawMessage(`{"n":1}`), &actool.ToolContext{ToolUseID: "call_1"})
		if safe {
			if err != nil || f.runs != 1 || len(f.blocks) != 0 {
				t.Fatalf("repeatable tool was not run once: %v runs=%d blocks=%v", err, f.runs, f.blocks)
			}
			continue
		}
		if !errors.Is(err, ErrContinuationBlocked) || f.runs != 0 || len(f.blocks) != 1 || f.blocks[0] != "call_1:uncertain" {
			t.Fatalf("entered call of unknown outcome: %v runs=%d blocks=%v", err, f.runs, f.blocks)
		}
		// It stays held on every later entry, and the model is never asked.
		if _, err := c2.wrapTools([]actool.CoreTool{f.tool})[0].Call(ctx2, json.RawMessage(`{"n":1}`), &actool.ToolContext{ToolUseID: "call_1"}); !errors.Is(err, ErrContinuationBlocked) || f.runs != 0 {
			t.Fatalf("uncertain call entered later: %v runs=%d", err, f.runs)
		}
		if _, _, _, err := c2.Provider(model).Complete(ctx2, answered("call_1")); err != nil || model.asked != 1 {
			t.Fatalf("model asked past an uncertain call (%d): %v", model.asked, err)
		}
	}
}

// A call that a hook or a denied approval answered without entering the body
// is settled, so the conversation moves on instead of replaying forever. A tool
// request outside a restorable conversation is refused.
func TestContinuationSettlesRefusedCallAndRejectsUnidentifiedConversation(t *testing.T) {
	f := newContinuationFixture(t)
	model := &planCountingProvider{}
	c, ctx := f.process(t, false)
	p := c.Provider(model)
	if _, _, _, err := p.Complete(ctx, llm.CompletionRequest{}); err != nil {
		t.Fatal(err)
	}
	model.text = true
	if _, stop, _, err := p.Complete(ctx, answered("call_1")); err != nil || stop != "end_turn" || model.asked != 2 || f.runs != 0 {
		t.Fatalf("refused call was not settled: %s %v asked=%d", stop, err, model.asked)
	}
	model.text = false
	if _, _, _, err := p.Complete(WithRunInfo(t.Context(), RunInfo{TaskID: f.task.ID}), llm.CompletionRequest{}); err == nil {
		t.Fatal("tool request accepted outside a durable conversation")
	}
	// A cancelled body records nothing and leaves the call entered.
	if _, _, _, err := p.Complete(ctx, llm.CompletionRequest{}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancelling := actool.Build(actool.Spec{Name: "effect", Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			cancel()
			return actool.Result{}, context.Canceled
		}})
	_, _ = c.wrapTools([]actool.CoreTool{cancelling})[0].Call(cctx, json.RawMessage(`{"n":1}`), &actool.ToolContext{ToolUseID: "call_1"})
	open, err := f.d.OpenChatGPTPlanModelResponse(t.Context(), f.task.ID, "exp-worker")
	if err != nil || open == nil || open.Calls[0].State != db.PlanCallExecuting || len(open.Calls[0].Result) != 0 {
		t.Fatalf("interrupted call recorded an outcome: %+v %v", open, err)
	}
}
