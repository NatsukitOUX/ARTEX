package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/faultpoint"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

// Continuation makes the model/tool exchange of one guarded ChatGPT Plan task
// durable. It is created by the server when a panel process takes exclusive
// ownership of the task and is carried on the task's run contexts.
//
// Two wrappers use it. The provider wrapper stores every model response that
// requests tools before the agent loop sees it, and hands a stored response
// back instead of asking the model again while any of its calls lacks a
// result. The tool wrapper records each call's entry and result, returns the
// recorded result of a call that already completed, and refuses to re-enter a
// call whose earlier entry may have changed something.
//
// Neither wrapper grants anything. A replayed call goes through the same
// hooks, approvals, scope checks, action journal and runner admission as the
// original; this type only makes sure it is the same call.
type Continuation struct {
	TaskID   int64
	Instance uuid.UUID
	DB       *db.DB
	Claim    *db.ChatGPTPlanTaskClaim
	// ReplaySafe reports whether a tool body that an earlier process entered,
	// and that wrote no action-journal row, may be entered again. It must be
	// true only for tools that read, or that act solely through the sandbox
	// dispatch. Nil means no tool is.
	ReplaySafe func(tool string) bool
	// Block is called when a call's outcome cannot be established. It must
	// hold and pause the task.
	Block func(intentID int64, toolUseID, executionID, classification, reason string)
	// HoldOnModelError holds the task when a model request that was sent ends
	// in an error (a usage limit, a refused credential, an interrupted or
	// incomplete stream). The agent loop would otherwise go on and ask the
	// model again for the next turn or the next intent. It is set for a task
	// whose provider is the live plan route, where every further request is a
	// charge against the owner's plan and a decision for the owner.
	// ModelErrorReason turns the error into the text of the hold; it must not
	// return model output, target content or a credential.
	HoldOnModelError bool
	ModelErrorReason func(error) string
	// Route is db.ChatGPTPlanRouteLive when the provider is the live plan
	// route. A live request is counted against Limits as well as the task's
	// budget, and is entered in the usage ledger as live.
	Route  string
	Limits db.ChatGPTPlanRequestLimits
	// FailureKind turns a failed request's error into a fixed label for the
	// usage ledger. Nil records "unclassified".
	FailureKind func(error) string
	// TemporaryRetries is how many times a request that failed with a
	// temporary upstream condition is sent again, after RetryDelay. Zero, the
	// default, sends nothing again: the task is held and the owner decides.
	// Every retry is a request of its own: it is reserved, counted against
	// every limit and entered in the ledger before it is sent.
	TemporaryRetries int
	// Retryable reports whether an error is a temporary upstream condition
	// that arrived before any of the response. Nil means nothing is.
	Retryable func(error) bool
	// RetryDelay is the wait before retry n (1-based). Nil waits one second
	// doubled per retry, at most thirty.
	RetryDelay func(n int) time.Duration
}

// ErrContinuationBlocked is returned to the agent loop for a call that cannot
// run because its earlier outcome is unknown.
var ErrContinuationBlocked = errors.New("guarded Plan tool call is held: its earlier outcome cannot be established")

type continuationKey struct{}

// WithContinuation attaches c to a task's run context.
func WithContinuation(ctx context.Context, c *Continuation) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, continuationKey{}, c)
}

// ContinuationFrom returns the continuation of the running guarded task.
func ContinuationFrom(ctx context.Context) *Continuation {
	c, _ := ctx.Value(continuationKey{}).(*Continuation)
	return c
}

// ContinuationCall identifies the stored tool call a tool body runs for.
type ContinuationCall struct {
	SessionID string
	ToolUseID string
	IntentID  int64
	// Attempts counts entries into the tool body across panel processes.
	Attempts int
	// Resumed is set by the action journal when this call's journal row was
	// written by an earlier entry. The dispatch must then consult the runner.
	Resumed bool

	blocked        bool
	executionID    string
	classification string
	reason         string
}

// Block marks the running call's outcome as not establishable. The tool
// wrapper then records it and holds the task instead of storing a result.
func (c *ContinuationCall) Block(executionID, classification, reason string) {
	if c == nil {
		return
	}
	c.blocked, c.executionID, c.classification, c.reason = true, executionID, classification, reason
}

// Blocked reports whether the call was blocked, and how.
func (c *ContinuationCall) Blocked() (classification, reason string, blocked bool) {
	if c == nil {
		return "", "", false
	}
	return c.classification, c.reason, c.blocked
}

type continuationCallKey struct{}

// WithContinuationCall attaches the stored call a tool body runs for. The tool
// wrapper is the only production caller.
func WithContinuationCall(ctx context.Context, call *ContinuationCall) context.Context {
	return context.WithValue(ctx, continuationCallKey{}, call)
}

// ContinuationCallFrom returns the stored call the current tool body runs for,
// or nil outside a guarded task.
func ContinuationCallFrom(ctx context.Context) *ContinuationCall {
	c, _ := ctx.Value(continuationCallKey{}).(*ContinuationCall)
	return c
}

// applyContinuation wraps a session's tools when its task is guarded.
func applyContinuation(ctx context.Context, opts *agentcore.Options) {
	c := ContinuationFrom(ctx)
	if c == nil {
		return
	}
	opts.Tools = c.wrapTools(opts.Tools)
}

func (c *Continuation) wrapTools(tools []actool.CoreTool) []actool.CoreTool {
	if tools == nil {
		return nil
	}
	out := make([]actool.CoreTool, len(tools))
	for n, t := range tools {
		if _, done := t.(*continuationTool); done {
			out[n] = t
			continue
		}
		out[n] = &continuationTool{CoreTool: t, c: c}
	}
	return out
}

type continuationTool struct {
	actool.CoreTool
	c *Continuation
}

type storedToolResult struct {
	Content []llm.ContentBlock `json:"content"`
	IsError bool               `json:"is_error"`
	Extra   []llm.Message      `json:"extra,omitempty"`
}

const continuationResultLimit = 4 << 20

func (t *continuationTool) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	c := t.c
	session := transcript.SessionIDFrom(ctx)
	if tc == nil || tc.ToolUseID == "" || session == "" {
		return actool.Errorf("Blocked: this guarded tool call has no durable identity and was not run."), nil
	}
	if err := c.Claim.Alive(ctx); err != nil {
		return actool.Errorf("Blocked: this panel process no longer owns the guarded task; the call was not run."), nil
	}
	intentID := RunInfoFrom(ctx).IntentID
	stored, err := c.DB.BeginChatGPTPlanToolCall(ctx, c.TaskID, session, tc.ToolUseID, t.Name(), input, intentID)
	if err != nil {
		return actool.Errorf(fmt.Sprintf("Blocked: the call does not match the stored model response and was not run (%v).", err)), nil
	}
	call := &ContinuationCall{SessionID: session, ToolUseID: tc.ToolUseID, IntentID: intentID, Attempts: stored.Attempts}
	switch stored.State {
	case db.PlanCallCompleted:
		// Completed by an earlier entry. The model is told the recorded result;
		// the body does not run again.
		var saved storedToolResult
		if err := json.Unmarshal(stored.Result, &saved); err != nil {
			return actool.Errorf("The call completed earlier but its recorded result is unreadable. It was not run again."), nil
		}
		return actool.Result{Content: saved.Content, IsError: saved.IsError, Extra: saved.Extra}, nil
	case db.PlanCallUncertain:
		c.block(intentID, tc.ToolUseID, "", "uncertain", stored.Reason)
		return actool.Result{}, ErrContinuationBlocked
	case db.PlanCallExecuting:
		// An earlier process entered this body and recorded no result. Only a
		// body whose sole effect is the sandbox dispatch may be entered again:
		// the dispatch itself then decides from the runner's receipt. A body
		// that read only is safe as well. Anything else may already have
		// written, so it is not run and not answered.
		if !stored.Dispatched && (c.ReplaySafe == nil || !c.ReplaySafe(t.Name())) {
			reason := fmt.Sprintf("tool %s was entered by an earlier panel process and recorded no result; whether it changed ARTEX state is unknown", t.Name())
			c.uncertain(session, tc.ToolUseID, intentID, "", "uncertain", reason)
			return actool.Result{}, ErrContinuationBlocked
		}
	}
	res, err := t.CoreTool.Call(WithContinuationCall(ctx, call), input, tc)
	if call.blocked {
		c.uncertain(session, tc.ToolUseID, intentID, call.executionID, call.classification, call.reason)
		return actool.Result{}, ErrContinuationBlocked
	}
	if ctx.Err() != nil {
		// Interrupted. Nothing is recorded: the call stays entered, and the next
		// entry classifies it from what is durable.
		return res, err
	}
	if err != nil {
		res = actool.Errorf("Error: " + err.Error())
	}
	faultpoint.Hit(faultpoint.PlanToolExecuted, t.Name())
	raw, merr := json.Marshal(storedToolResult{Content: res.Content, IsError: res.IsError, Extra: res.Extra})
	if merr != nil || len(raw) > continuationResultLimit {
		res = actool.Errorf("The call ran, but its result was too large to retain and is not available.")
		raw, _ = json.Marshal(storedToolResult{Content: res.Content, IsError: true})
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := c.DB.CompleteChatGPTPlanToolCall(saveCtx, c.TaskID, session, tc.ToolUseID, raw, res.IsError); err != nil {
		// The body ran and its result could not be stored. Do not continue the
		// conversation on a result that would be lost by a restart.
		c.block(intentID, tc.ToolUseID, "", "unavailable", "tool result could not be stored: "+err.Error())
		return actool.Result{}, ErrContinuationBlocked
	}
	faultpoint.Hit(faultpoint.PlanToolCompleted, t.Name())
	return res, nil
}

func (c *Continuation) uncertain(session, toolUseID string, intentID int64, executionID, classification, reason string) {
	if classification != "unavailable" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = c.DB.MarkChatGPTPlanToolCallUncertain(ctx, c.TaskID, session, toolUseID, reason)
		cancel()
	}
	c.block(intentID, toolUseID, executionID, classification, reason)
}

func (c *Continuation) block(intentID int64, toolUseID, executionID, classification, reason string) {
	if c.Block != nil {
		c.Block(intentID, toolUseID, executionID, classification, reason)
	}
}

// ReissuedToolCall builds the stored model response with which an operator
// retry attempt begins its conversation: one request for the original tool with
// the original arguments, under the attempt's own tool-use id. The provider
// wrapper replays it like any stored response, so the model is not asked and
// the call meets every gate a model-issued call meets.
func ReissuedToolCall(toolUseID, toolName, input string) ([]byte, string, error) {
	if toolUseID == "" || toolName == "" || !json.Valid([]byte(input)) {
		return nil, "", errors.New("the original tool call cannot be re-issued")
	}
	raw, err := json.Marshal(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockToolUse, ID: toolUseID, Name: toolName, Input: json.RawMessage(input)},
	}})
	return raw, "tool_use", err
}

// Provider wraps a guarded task's model provider.
func (c *Continuation) Provider(inner llm.Provider) llm.Provider {
	return &continuationProvider{inner: inner, c: c}
}

type continuationProvider struct {
	inner llm.Provider
	c     *Continuation
}

// next returns the next assistant message of a conversation: the stored one
// while it is unanswered, otherwise a new one from ask, stored before it is
// returned. replayed tells the caller no model was contacted.
func (p *continuationProvider) next(ctx context.Context, req llm.CompletionRequest, ask func(context.Context) (llm.Message, string, llm.Usage, error)) (msg llm.Message, stop string, usage llm.Usage, err error) {
	c := p.c
	if err = c.Claim.Alive(ctx); err != nil {
		return msg, "", usage, fmt.Errorf("guarded Plan task is not owned by this panel process: %w", err)
	}
	session := transcript.SessionIDFrom(ctx)
	if session == "" {
		// Not a conversation ARTEX can restore. Text is fine; a tool request is not.
		msg, stop, usage, err = p.metered(ctx, session, ask)
		if err == nil && len(msg.ToolUses()) > 0 {
			err = errors.New("guarded Plan model requested a tool outside a durable conversation")
		}
		return
	}
	open, err := c.DB.OpenChatGPTPlanModelResponse(ctx, c.TaskID, session)
	if err != nil {
		return
	}
	if open != nil {
		answered := map[string]bool{}
		for _, m := range req.Messages {
			for _, b := range m.Content {
				if b.Type == llm.BlockToolResult {
					answered[b.ToolUseID] = true
				}
			}
		}
		all := true
		for _, call := range open.Calls {
			if answered[call.ToolUseID] && call.State == db.PlanCallReceived {
				// Answered without entering the tool body: a hook, a denied
				// approval or a permission check refused it.
				if err = c.DB.SettleUnenteredChatGPTPlanToolCall(ctx, c.TaskID, session, call.ToolUseID); err != nil {
					return
				}
				call.State = db.PlanCallCompleted
			}
			all = all && answered[call.ToolUseID] && call.State == db.PlanCallCompleted
		}
		if !all {
			// A tool call of the stored response has no result yet. It is
			// reconciled first; the model is not asked.
			if open.Instance != c.Instance.String() {
				if err = c.DB.AdoptChatGPTPlanModelResponse(ctx, open.ID, c.Instance); err != nil {
					return
				}
			}
			if err = json.Unmarshal(open.Message, &msg); err != nil {
				return msg, "", usage, fmt.Errorf("stored model response is unreadable: %w", err)
			}
			// The message column is JSONB, which reformats. The arguments are
			// handed back byte for byte as the model sent them, so every digest
			// taken over them matches the one taken before the restart.
			original := make(map[string]string, len(open.Calls))
			for _, call := range open.Calls {
				original[call.ToolUseID] = call.Input
			}
			for n := range msg.Content {
				if b := &msg.Content[n]; b.Type == llm.BlockToolUse {
					input, ok := original[b.ID]
					if !ok {
						return msg, "", usage, errors.New("stored model response names a tool call that was not stored")
					}
					b.Input = json.RawMessage(input)
				}
			}
			return msg, open.StopReason, llm.Usage{}, nil
		}
		if err = c.DB.CloseChatGPTPlanModelResponse(ctx, open.ID); err != nil {
			return
		}
	}
	// A new model response. None is requested while another conversation of
	// this task still holds a call suspended by an earlier process.
	for {
		var waiting int
		if waiting, err = c.DB.SuspendedChatGPTPlanResponsesElsewhere(ctx, c.TaskID, session, c.Instance); err != nil {
			return
		}
		if waiting == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return msg, "", usage, context.Cause(ctx)
		case <-time.After(250 * time.Millisecond):
		}
	}
	if msg, stop, usage, err = p.metered(ctx, session, ask); err != nil {
		return
	}
	uses := msg.ToolUses()
	if len(uses) == 0 {
		return
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	calls := make([]db.ChatGPTPlanToolCall, len(uses))
	for n, u := range uses {
		calls[n] = db.ChatGPTPlanToolCall{ToolUseID: u.ID, ToolName: u.Name, Input: string(u.Input)}
	}
	// Stored before the agent loop can request an approval or enter a tool. If
	// this fails the response is dropped and nothing it asked for happens.
	if _, err = c.DB.StoreChatGPTPlanModelResponse(ctx, c.TaskID, session, c.Instance, raw, stop, calls); err != nil {
		return msg, "", usage, fmt.Errorf("model response could not be made durable: %w", err)
	}
	return
}

// ErrContinuationBudget is returned instead of a model response when the
// guarded task has used its model request budget.
var ErrContinuationBudget = errors.New("guarded Plan task is held: its model request budget is used")

// metered counts one model request against the task's budget, and a live one
// against the daily limits, before it is sent, and records how it ended. A
// request that cannot be counted is not sent. When a limit is used the task
// is held and the model is not asked.
// meteredCall is the reservation one model HTTP request is sent under. It
// travels in the context of the call, so a provider that has to send again
// (CountResend) can count the second request too.
type meteredCall struct {
	c       *Continuation
	session string
	id      int64
	attempt int
	// resends counts the second requests sent after a 401 and a refresh.
	resends int
}

type meteredCallKey struct{}

// reserve counts one model request before it is sent. A refusal is returned
// as ErrContinuationBudget with the reason to hold the task for.
func (c *Continuation) reserve(ctx context.Context, session string, attempt int) (int64, string, error) {
	id, used, err := c.DB.ReserveChatGPTPlanModelRequestWith(ctx, db.ChatGPTPlanReservation{
		TaskID: c.TaskID, Session: session, Instance: c.Instance, Route: c.Route, Attempt: attempt, Limits: c.Limits})
	var limit *db.ChatGPTPlanLimitError
	switch {
	case errors.Is(err, db.ErrChatGPTPlanBudgetExhausted):
		return 0, fmt.Sprintf("the task has used its model request budget (%d of %d); the model was not asked again", used.Requests, used.Limit), ErrContinuationBudget
	case errors.As(err, &limit):
		return 0, limit.Error() + "; the model was not asked", fmt.Errorf("%w: %s", ErrContinuationBudget, limit.Error())
	case err != nil:
		return 0, "", fmt.Errorf("model request could not be counted and was not sent: %w", err)
	}
	return id, "", nil
}

// ResendRefusedError is why a request was not sent a second time.
type ResendRefusedError struct {
	Reason string
	Err    error
}

func (e *ResendRefusedError) Error() string { return e.Err.Error() }
func (e *ResendRefusedError) Unwrap() error { return e.Err }

// CountResend is called by a provider before it sends the request of this
// call a second time (after a 401 and a token refresh). The first request is
// closed in the ledger under failedAs and the second is reserved like any
// request: against the task's budget and the daily limits. An error means
// the second request must not be sent. Outside a metered call it refuses.
func CountResend(ctx context.Context, failedAs string) error {
	call, _ := ctx.Value(meteredCallKey{}).(*meteredCall)
	if call == nil {
		return &ResendRefusedError{Err: errors.New("a model request outside a counted call is not sent again")}
	}
	c := call.c
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	if err := c.DB.FinishChatGPTPlanModelRequestAs(saveCtx, call.id, failedAs, 0, 0); err != nil {
		slog.Warn("[plan] model request outcome not recorded", "task", c.TaskID, "request", call.id, "err", err)
	}
	cancel()
	call.id = 0
	faultpoint.Hit(faultpoint.PlanModelResend, strconv.FormatInt(c.TaskID, 10))
	id, reason, err := c.reserve(ctx, call.session, call.attempt+1)
	if err != nil {
		return &ResendRefusedError{Reason: reason, Err: err}
	}
	call.id, call.attempt, call.resends = id, call.attempt+1, call.resends+1
	faultpoint.Hit(faultpoint.PlanModelReserved, strconv.FormatInt(c.TaskID, 10))
	return nil
}

func (p *continuationProvider) metered(ctx context.Context, session string, ask func(context.Context) (llm.Message, string, llm.Usage, error)) (llm.Message, string, llm.Usage, error) {
	c := p.c
	// attempt numbers every HTTP request of this call; retries counts only
	// the opt-in resends after a temporary failure.
	for attempt, retries := 1, 0; ; attempt, retries = attempt+1, retries+1 {
		id, reason, err := c.reserve(ctx, session, attempt)
		if err != nil {
			if reason != "" {
				c.block(RunInfoFrom(ctx).IntentID, "", "", "unavailable", reason)
			}
			return llm.Message{}, "", llm.Usage{}, err
		}
		call := &meteredCall{c: c, session: session, id: id, attempt: attempt}
		faultpoint.Hit(faultpoint.PlanModelReserved, strconv.FormatInt(c.TaskID, 10))
		msg, stop, usage, askErr := ask(context.WithValue(ctx, meteredCallKey{}, call))
		// A resend inside the call was counted as a request of its own.
		id, attempt = call.id, call.attempt
		var refused *ResendRefusedError
		if errors.As(askErr, &refused) {
			// The second request was not sent; the first is already closed.
			if refused.Reason != "" {
				c.block(RunInfoFrom(ctx).IntentID, "", "", "unavailable", refused.Reason)
			} else if c.HoldOnModelError && ctx.Err() == nil {
				c.block(RunInfoFrom(ctx).IntentID, "", "", "unavailable", "the model request was refused (HTTP 401) and was not sent again: "+refused.Error())
			}
			return msg, stop, usage, askErr
		}
		kind := ""
		if askErr != nil {
			kind = "unclassified"
			if c.FailureKind != nil {
				kind = c.FailureKind(askErr)
			}
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := c.DB.FinishChatGPTPlanModelRequestAs(saveCtx, id, kind, int64(usage.InputTokens), int64(usage.OutputTokens)); err != nil {
			// The request stays counted as sent, which is the safe reading.
			slog.Warn("[plan] model request outcome not recorded", "task", c.TaskID, "request", id, "err", err)
		}
		cancel()
		if askErr != nil && ctx.Err() == nil && retries < c.TemporaryRetries && c.Retryable != nil && c.Retryable(askErr) {
			wait := time.Duration(1<<min(retries, 5)) * time.Second
			if c.RetryDelay != nil {
				wait = c.RetryDelay(retries + 1)
			}
			slog.Info("[plan] temporary model failure; the request will be sent again", "task", c.TaskID, "retry", retries+1, "of", c.TemporaryRetries, "wait", wait.String())
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return msg, stop, usage, askErr
			case <-timer.C:
			}
			continue
		}
		if askErr != nil && c.HoldOnModelError && ctx.Err() == nil {
			why := "the model request failed"
			if c.ModelErrorReason != nil {
				why = c.ModelErrorReason(askErr)
			}
			if call.resends > 0 {
				why += " (sent a second time after a token refresh; both requests were counted)"
			}
			if retries > 0 {
				why += fmt.Sprintf(" (after %d automatic retries)", retries)
			}
			c.block(RunInfoFrom(ctx).IntentID, "", "", "unavailable", why+"; the model was not asked again")
		}
		return msg, stop, usage, askErr
	}
}

func (p *continuationProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return p.next(ctx, req, func(ctx context.Context) (llm.Message, string, llm.Usage, error) { return p.inner.Complete(ctx, req) })
}

// Stream buffers the provider's stream: the response has to be stored whole
// before any of it reaches the agent loop.
func (p *continuationProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		msg, stop, usage, err := p.next(ctx, req, func(ctx context.Context) (llm.Message, string, llm.Usage, error) {
			acc := llm.NewAccumulator()
			for ev, err := range p.inner.Stream(ctx, req) {
				if err != nil {
					return llm.Message{}, "", llm.Usage{}, err
				}
				acc.Add(ev)
			}
			return acc.Message(), acc.StopReason, acc.Usage, nil
		})
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		events := []llm.StreamEvent{{Type: llm.SEMessageStart}}
		for _, b := range msg.Content {
			switch b.Type {
			case llm.BlockText:
				events = append(events, llm.StreamEvent{Type: llm.SETextDelta, Text: b.Text})
			case llm.BlockThinking:
				if b.Thinking != "" {
					events = append(events, llm.StreamEvent{Type: llm.SEThinkingDelta, Text: b.Thinking})
				}
				if b.Signature != "" {
					events = append(events, llm.StreamEvent{Type: llm.SEThinkingSignature, Text: b.Signature})
				}
				// A following thinking block must not merge into this one.
				events = append(events, llm.StreamEvent{Type: llm.SETextDelta, Text: ""})
			case llm.BlockRedactedThinking:
				events = append(events, llm.StreamEvent{Type: llm.SERedactedThinking, Text: b.Data})
			case llm.BlockToolUse:
				events = append(events, llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: b.ID, ToolName: b.Name},
					llm.StreamEvent{Type: llm.SEToolInputJSON, Text: string(b.Input)})
				if b.ThoughtSignature != "" {
					events = append(events, llm.StreamEvent{Type: llm.SEToolUseSignature, Text: b.ThoughtSignature})
				}
			}
		}
		events = append(events, llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: stop, Usage: usage}, llm.StreamEvent{Type: llm.SEMessageStop})
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}
