package chatgptplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

func fixtureGrant() PrototypeGrant {
	return PrototypeGrant{AccountID: 7, OwnerSubject: "fixture-user", ActorSubject: "fixture-user", Consent: true, Scopes: "openid resource.invoke chatgpt.tokens.use.direct", Model: "fixture-model"}
}

func fixtureProvider(t *testing.T, handler http.HandlerFunc, token PrototypeTokenSource) (*CompatibilityProvider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if token == nil {
		token = func(_ context.Context, account int64, force bool) (string, error) {
			if account != 7 || force {
				t.Errorf("token resolution account=%d force=%v", account, force)
			}
			return "synthetic-access", nil
		}
	}
	p, err := NewCompatibilityProvider(CompatibilityConfig{ResponsesURL: srv.URL + "/v1/responses", Grant: fixtureGrant(), Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return p, srv
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	for _, event := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
	}
}

func collect(p llm.Provider, ctx context.Context, req llm.CompletionRequest) ([]llm.StreamEvent, error) {
	var events []llm.StreamEvent
	for e, err := range p.Stream(ctx, req) {
		if err != nil {
			return events, err
		}
		events = append(events, e)
	}
	return events, nil
}

func TestCompatibilityRequestSerializesMultiTurnAndNamespace(t *testing.T) {
	req := llm.CompletionRequest{
		System: []string{"You are a harmless fixture assistant.", "Use fixture data only."},
		Messages: []llm.Message{
			llm.UserText("Read synthetic status"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "call_1", Name: "fixture_echo", Input: json.RawMessage(`{"value":"hello"}`)}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call_1", "hello", false)}},
			llm.UserText("Summarize synthetic status"),
		},
		Tools: []llm.ToolSchema{{Name: "fixture_echo", Description: "Echo a harmless value", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}}}},
	}
	body, allowed, err := buildCompatibilityRequest("fixture-model", req, false)
	if err != nil {
		t.Fatal(err)
	}
	if !allowed["fixture_echo"] {
		t.Fatal("fixture function not allowlisted")
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"max_output_tokens", "temperature", "previous_response_id", "conversation", "metadata", "tool_search"} {
		if _, ok := got[forbidden]; ok {
			t.Fatalf("forbidden field %q", forbidden)
		}
	}
	if got["store"] != false || got["stream"] != true || got["model"] != "fixture-model" {
		t.Fatalf("request controls: %v", got)
	}
	if got["instructions"] != "You are a harmless fixture assistant.\n\nUse fixture data only." {
		t.Fatalf("instructions: %v", got["instructions"])
	}
	items := got["input"].([]any)
	if len(items) != 4 {
		t.Fatalf("input items = %d, want 4", len(items))
	}
	if items[0].(map[string]any)["role"] != "user" || items[1].(map[string]any)["type"] != "function_call" || items[2].(map[string]any)["type"] != "function_call_output" || items[3].(map[string]any)["content"] != "Summarize synthetic status" {
		t.Fatalf("history order: %v", items)
	}
	if items[1].(map[string]any)["namespace"] != "artex_fixture" || items[1].(map[string]any)["name"] != "fixture_echo" {
		t.Fatalf("function call namespace: %v", items[1])
	}
	tools := got["tools"].([]any)
	ns := tools[0].(map[string]any)
	if ns["type"] != "namespace" || ns["name"] != "artex_fixture" || ns["tools"].([]any)[0].(map[string]any)["name"] != "fixture_echo" {
		t.Fatalf("namespace: %v", ns)
	}
}

func TestCompatibilityStreamToolTextUsageAndCompletion(t *testing.T) {
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer synthetic-access" {
			t.Errorf("unexpected request metadata")
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		if json.Unmarshal(body, &payload) != nil || payload["stream"] != true || payload["store"] != false {
			t.Errorf("invalid request shape")
		}
		sse(w,
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_fixture","name":"fixture_echo","namespace":"artex_fixture","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","delta":"{\"value\":\"OK\"}"}`,
			`{"type":"response.function_call_arguments.done","arguments":"{\"value\":\"OK\"}"}`,
			`{"type":"response.output_text.delta","delta":"OK"}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":11,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}}}`,
		)
	}, nil)
	req := llm.CompletionRequest{Messages: []llm.Message{llm.UserText("Use harmless fixture")}, Tools: []llm.ToolSchema{{Name: "fixture_echo", InputSchema: map[string]any{"type": "object"}}}}
	events, err := collect(p, context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	acc := llm.NewAccumulator()
	for _, e := range events {
		acc.Add(e)
	}
	msg := acc.Message()
	uses := msg.ToolUses()
	if len(uses) != 1 || uses[0].Name != "fixture_echo" || uses[0].ID != "call_fixture" || string(uses[0].Input) != `{"value":"OK"}` {
		t.Fatalf("tool result: %+v", uses)
	}
	if msg.Text() != "OK" || acc.StopReason != "end_turn" {
		t.Fatalf("text/stop: %q %q", msg.Text(), acc.StopReason)
	}
	if acc.Usage.InputTokens != 11 || acc.Usage.OutputTokens != 3 || acc.Usage.CacheReadTokens != 2 {
		t.Fatalf("usage: %+v", acc.Usage)
	}
	if events[len(events)-1].Type != llm.SEMessageStop {
		t.Fatalf("last event: %+v", events[len(events)-1])
	}
}

func TestCompatibilityGrantAndUnsupportedOptionsFailBeforeNetwork(t *testing.T) {
	var calls atomic.Int32
	p, srv := fixtureProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		sse(w, `{"type":"response.completed","response":{"status":"completed"}}`)
	}, nil)
	for _, mutate := range []func(*PrototypeGrant){
		func(g *PrototypeGrant) { g.Consent = false }, func(g *PrototypeGrant) { g.ActorSubject = "another-user" }, func(g *PrototypeGrant) { g.Scopes = "openid" }, func(g *PrototypeGrant) { g.AccountID = 0 },
	} {
		g := fixtureGrant()
		mutate(&g)
		if _, err := NewCompatibilityProvider(CompatibilityConfig{ResponsesURL: srv.URL + "/v1/responses", Grant: g, Token: func(context.Context, int64, bool) (string, error) { return "x", nil }}); err == nil {
			t.Fatal("invalid grant accepted")
		}
	}
	if _, err := NewCompatibilityProvider(CompatibilityConfig{ResponsesURL: "https://api.openai.com/v1/responses", Grant: fixtureGrant(), Token: func(context.Context, int64, bool) (string, error) { return "x", nil }}); err == nil {
		t.Fatal("non-mock endpoint accepted")
	}
	for _, req := range []llm.CompletionRequest{
		{DynamicBoundary: 1}, {MaxTokens: -1}, {Temperature: new(float64)}, {Stop: []string{"stop"}}, {Tools: []llm.ToolSchema{{Name: "Bash", InputSchema: map[string]any{"type": "object"}}}},
	} {
		_, err := collect(p, context.Background(), req)
		var api *APIError
		if !errors.As(err, &api) || api.Kind != KindUnsupported {
			t.Fatalf("request not rejected: %v", err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("network calls before validation = %d", calls.Load())
	}
}

func TestCompatibilityLocalGraphFixtureToolAllowlist(t *testing.T) {
	for _, name := range []string{"add_intent", "record_fact", "WebFetch", "TodoWrite"} {
		if !compatibleToolName(name, true) || compatibleToolName(name, false) {
			t.Fatalf("fixture tool policy: %s", name)
		}
	}
	for _, name := range []string{"Bash", "run_nmap", "shell_open", "mcp__external__call"} {
		if compatibleToolName(name, true) {
			t.Fatalf("unsafe tool admitted: %s", name)
		}
	}
}

func TestCompatibilityDynamicBoundaryPreservesSystemSegments(t *testing.T) {
	body, _, err := buildCompatibilityRequest("fixture-model", llm.CompletionRequest{System: []string{"stable system", "dynamic task"}, DynamicBoundary: 1}, false)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["instructions"] != "stable system\n\ndynamic task" {
		t.Fatalf("instructions=%v", payload["instructions"])
	}
	if _, present := payload["dynamic_boundary"]; present {
		t.Fatal("local cache hint sent over wire")
	}
	if _, _, err := buildCompatibilityRequest("fixture-model", llm.CompletionRequest{System: []string{"only"}, DynamicBoundary: 2}, false); err == nil {
		t.Fatal("invalid cache boundary accepted")
	}
}

func TestCompatibilityRejectsOrphanAndUnansweredToolHistory(t *testing.T) {
	for _, history := range [][]llm.Message{
		{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("missing", "synthetic", false)}}},
		{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "call_1", Name: "fixture_echo", Input: json.RawMessage(`{}`)}}}},
	} {
		if _, _, err := buildCompatibilityRequest("fixture-model", llm.CompletionRequest{Messages: history}, false); err == nil {
			t.Fatalf("invalid history accepted: %+v", history)
		}
	}
}

func TestCompatibilityPreStreamRefreshAndNoFallback(t *testing.T) {
	var requests atomic.Int32
	var forceCalls atomic.Int32
	token := func(_ context.Context, accountID int64, force bool) (string, error) {
		if accountID != 7 {
			t.Errorf("wrong account %d", accountID)
		}
		if force {
			forceCalls.Add(1)
			return "renewed", nil
		}
		return "expired", nil
	}
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") == "Bearer expired" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_token"}}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer renewed" {
			t.Error("renewed credential missing")
		}
		sse(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":2}}}`)
	}, token)
	if _, err := collect(p, context.Background(), llm.CompletionRequest{}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || forceCalls.Load() != 1 {
		t.Fatalf("requests=%d refreshes=%d", requests.Load(), forceCalls.Load())
	}
}

func TestCompatibilityQuotaAuthIncompleteRefusalAndNoRetry(t *testing.T) {
	cases := []struct {
		name   string
		status int
		events []string
		kind   ErrorKind
	}{
		{"quota-http", 429, nil, KindQuota},
		{"quota-stream", 200, []string{`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`}, KindQuota},
		{"auth-after-refresh", 401, nil, KindAuthentication},
		{"incomplete", 200, []string{`{"type":"response.incomplete"}`}, KindIncomplete},
		{"refusal", 200, []string{`{"type":"response.refusal.done"}`, `{"type":"response.completed","response":{"status":"completed"}}`}, KindRefusal},
		{"eof", 200, []string{`{"type":"response.output_text.delta","delta":"partial"}`}, KindIncomplete},
		{"empty", 200, []string{`{"type":"response.completed","response":{"status":"completed"}}`}, KindIncomplete},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			p, _ := fixtureProvider(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				if tc.status != 200 {
					w.WriteHeader(tc.status)
					code := "subscription_sharing_usage_limit_exceeded"
					if tc.status == 401 {
						code = "invalid_token"
					}
					_, _ = fmt.Fprintf(w, `{"error":{"code":"%s"}}`, code)
					return
				}
				sse(w, tc.events...)
			}, func(context.Context, int64, bool) (string, error) { return "synthetic", nil })
			_, err := collect(p, context.Background(), llm.CompletionRequest{})
			var api *APIError
			if !errors.As(err, &api) || api.Kind != tc.kind {
				t.Fatalf("error=%v, want %s", err, tc.kind)
			}
			want := int32(1)
			if tc.status == 401 {
				want = 2
			}
			if calls.Load() != want {
				t.Fatalf("requests=%d, want %d", calls.Load(), want)
			}
		})
	}
}

func TestCompatibilityCancellationStopsStream(t *testing.T) {
	started := make(chan struct{})
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"first\"}\n\n")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := collect(p, ctx, llm.CompletionRequest{}); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancellation succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not cancel")
	}
}

func TestCompatibilityTokenSourceFailureDoesNotSend(t *testing.T) {
	var calls atomic.Int32
	p, _ := fixtureProvider(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) }, func(context.Context, int64, bool) (string, error) {
		return "", errors.New("synthetic credential unavailable")
	})
	_, err := collect(p, context.Background(), llm.CompletionRequest{})
	if err == nil || !strings.Contains(err.Error(), "synthetic credential unavailable") || calls.Load() != 0 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}

func TestCompatibilityInterleavedToolsFailClosed(t *testing.T) {
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		sse(w,
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"a","name":"fixture_echo"}}`,
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"b","name":"fixture_echo"}}`,
			`{"type":"response.completed","response":{"status":"completed"}}`,
		)
	}, nil)
	_, err := collect(p, context.Background(), llm.CompletionRequest{Tools: []llm.ToolSchema{{Name: "fixture_echo", InputSchema: map[string]any{"type": "object"}}}})
	var api *APIError
	if !errors.As(err, &api) || api.BodyShape != "interleaved_tool_calls" {
		t.Fatalf("interleaved calls accepted: %v", err)
	}
}

func TestCompatibilitySequentialCallsAndResumedHistory(t *testing.T) {
	var requests atomic.Int32
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []compatItem `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if requests.Add(1) == 1 {
			sse(w,
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"a","name":"fixture_echo"}}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"value\":1}"}`,
				`{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"value\":1}"}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"b","name":"fixture_echo"}}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"b","arguments":"{\"value\":2}"}}`,
				`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":8,"output_tokens":4}}}`)
			return
		}
		if len(body.Input) != 5 || body.Input[1].CallID != "a" || body.Input[2].CallID != "b" || body.Input[3].CallID != "a" || body.Input[4].CallID != "b" {
			t.Errorf("resumed history ordering: %+v", body.Input)
		}
		sse(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":2}}}`)
	}, nil)
	tools := []llm.ToolSchema{{Name: "fixture_echo", InputSchema: map[string]any{"type": "object"}}}
	first, _, usage, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("synthetic")}, Tools: tools})
	if err != nil || usage.InputTokens != 8 || len(first.ToolUses()) != 2 {
		t.Fatalf("first turn: %+v %+v %v", first, usage, err)
	}
	if string(first.ToolUses()[0].Input) != `{"value":1}` || string(first.ToolUses()[1].Input) != `{"value":2}` {
		t.Fatalf("arguments: %+v", first.ToolUses())
	}
	second, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("synthetic"), first, {Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("a", "one", false), llm.ToolResultText("b", "two", false)}}}, Tools: tools})
	if err != nil || second.Text() != "OK" {
		t.Fatalf("second turn: %+v %v", second, err)
	}
}

func TestCompatibilityPinnedNormaDefaultCapUsesLocalBudget(t *testing.T) {
	var requests, calls atomic.Int32
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if _, present := payload["max_output_tokens"]; present {
			t.Error("unsupported API cap was sent")
		}
		if requests.Add(1) == 1 {
			sse(w,
				`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"fixture_call","name":"fixture_echo"}}`,
				`{"type":"response.function_call_arguments.delta","delta":"{}"}`,
				`{"type":"response.function_call_arguments.done","arguments":"{}"}`,
				`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":8,"output_tokens":3}}}`)
			return
		}
		sse(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":2}}}`)
	}, nil)
	fixture := actool.Build(actool.Spec{Name: "fixture_echo", Schema: map[string]any{"type": "object"}, Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		return actool.Text("synthetic"), nil
	}})
	sess := agentcore.NewSession(agentcore.Options{Provider: p, Tools: []actool.CoreTool{fixture}, PermissionMode: permission.ModeBypass, DisableBackgroundTasks: true, MaxTurns: 3})
	defer sess.Close()
	var terminal error
	var outputTokens int
	for ev, err := range sess.Prompt(context.Background(), "synthetic") {
		if err != nil {
			terminal = err
		}
		if ev.Terminal != nil {
			terminal = ev.Terminal.Err
			outputTokens = ev.Terminal.Usage.OutputTokens
		}
	}
	if terminal != nil || requests.Load() != 2 || calls.Load() != 1 || outputTokens != 5 {
		t.Fatalf("Norma budget compatibility: error=%v requests=%d tools=%d output_tokens=%d", terminal, requests.Load(), calls.Load(), outputTokens)
	}
}

func TestCompatibilityLocalBudgetAndIncompleteCallNeverReleaseTool(t *testing.T) {
	cases := []struct {
		name, bodyShape string
		events          []string
		cap             int
	}{
		{"stream bytes", "local_output_budget_exceeded", []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"a","name":"fixture_echo"}}`,
			`{"type":"response.function_call_arguments.delta","delta":"{\"value\":1}"}`,
			`{"type":"response.function_call_arguments.done","arguments":"{\"value\":1}"}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":2}}}`,
		}, 5},
		{"reported usage", "local_output_budget_exceeded", []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"a","name":"fixture_echo"}}`,
			`{"type":"response.function_call_arguments.done","arguments":"{}"}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":9}}}`,
		}, 5},
		{"missing usage", "local_output_budget_exceeded", []string{
			`{"type":"response.output_text.delta","delta":"OK"}`,
			`{"type":"response.completed","response":{"status":"completed"}}`,
		}, 5},
		{"default budget missing usage", "local_output_budget_exceeded", []string{
			`{"type":"response.output_text.delta","delta":"OK"}`,
			`{"type":"response.completed","response":{"status":"completed"}}`,
		}, 0},
		{"missing call completion", "incomplete_tool_arguments", []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"a","name":"fixture_echo"}}`,
			`{"type":"response.function_call_arguments.delta","delta":"{}"}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":2}}}`,
		}, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := fixtureProvider(t, func(w http.ResponseWriter, _ *http.Request) { sse(w, tc.events...) }, nil)
			events, err := collect(p, t.Context(), llm.CompletionRequest{MaxTokens: tc.cap, Tools: []llm.ToolSchema{{Name: "fixture_echo", InputSchema: map[string]any{"type": "object"}}}})
			var api *APIError
			if !errors.As(err, &api) || api.BodyShape != tc.bodyShape {
				t.Fatalf("got %v, want %s", err, tc.bodyShape)
			}
			for _, ev := range events {
				if ev.Type == llm.SEToolUseStart || ev.Type == llm.SEToolInputJSON {
					t.Fatal("tool released on budget or incomplete stream")
				}
			}
		})
	}
}

func TestCompatibilityCompleteHonorsLocalBudget(t *testing.T) {
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if _, present := payload["max_output_tokens"]; present {
			t.Error("unsupported cap sent")
		}
		sse(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":4,"output_tokens":2}}}`)
	}, nil)
	msg, _, usage, err := p.Complete(t.Context(), llm.CompletionRequest{MaxTokens: 2})
	if err != nil || msg.Text() != "OK" || usage.OutputTokens != 2 {
		t.Fatalf("complete: %q %+v %v", msg.Text(), usage, err)
	}
}

func TestCompatibilityRejectsHostedOutputItem(t *testing.T) {
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		sse(w, `{"type":"response.output_item.added","item":{"type":"file_search_call"}}`, `{"type":"response.completed","response":{"status":"completed"}}`)
	}, nil)
	_, err := collect(p, t.Context(), llm.CompletionRequest{})
	var api *APIError
	if !errors.As(err, &api) || api.BodyShape != "unsupported_output_item" {
		t.Fatalf("hosted output accepted: %v", err)
	}
}

func TestCompatibilityFailedStreamNeverReleasesTool(t *testing.T) {
	for _, terminal := range []string{`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`, `{"type":"response.incomplete"}`, `{"type":"response.refusal.done"}`} {
		t.Run(terminal, func(t *testing.T) {
			p, _ := fixtureProvider(t, func(w http.ResponseWriter, _ *http.Request) {
				sse(w,
					`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"fixture_call","name":"fixture_echo"}}`,
					`{"type":"response.function_call_arguments.delta","delta":"{}"}`,
					terminal,
					`{"type":"response.completed","response":{"status":"completed"}}`)
			}, nil)
			events, err := collect(p, context.Background(), llm.CompletionRequest{Tools: []llm.ToolSchema{{Name: "fixture_echo", InputSchema: map[string]any{"type": "object"}}}})
			if err == nil {
				t.Fatal("failed stream accepted")
			}
			for _, ev := range events {
				if ev.Type == llm.SEToolUseStart || ev.Type == llm.SEToolInputJSON {
					t.Fatalf("tool released before success: %+v", ev)
				}
			}
		})
	}
}

func TestCompatibilityDoesNotReplayBearerOnRedirect(t *testing.T) {
	var redirected atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer destination.Close()
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-access" {
			t.Error("source lost synthetic bearer")
		}
		http.Redirect(w, r, destination.URL+"/capture", http.StatusTemporaryRedirect)
	}, nil)
	_, err := collect(p, context.Background(), llm.CompletionRequest{})
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusTemporaryRedirect || redirected.Load() != 0 {
		t.Fatalf("redirect was followed or not rejected: err=%v destination_hits=%d", err, redirected.Load())
	}
}

func TestCompatibilityCompleteUsesSSE(t *testing.T) {
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["stream"] != true || payload["store"] != false {
			t.Error("Complete or Stream sent a non-streaming request")
		}
		sse(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":2}}}`)
	}, nil)
	events, err := collect(p, context.Background(), llm.CompletionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := []llm.StreamEventType{}
	for _, e := range events {
		got = append(got, e.Type)
	}
	if !reflect.DeepEqual(got, []llm.StreamEventType{llm.SETextDelta, llm.SEMessageDelta, llm.SEMessageStop}) {
		t.Fatalf("events=%v", got)
	}
	if _, reason, _, err := p.Complete(context.Background(), llm.CompletionRequest{}); err != nil || reason != "end_turn" {
		t.Fatalf("Complete over SSE: reason=%q err=%v", reason, err)
	}
}
