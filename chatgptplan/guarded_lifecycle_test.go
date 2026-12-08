package chatgptplan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// This exercises Norma's task-shaped model/tool loop with local-only graph
// mutations. It intentionally does not instantiate ARTEX's production agents.
type fixtureApproval struct {
	allow bool
	seen  atomic.Int32
}

func (a *fixtureApproval) PreToolUse(_ context.Context, _ string, _ []byte) (bool, string, []byte) {
	a.seen.Add(1)
	return !a.allow, "synthetic approval denied", nil
}
func (*fixtureApproval) PostToolUse(context.Context, string, []byte, []byte, bool) {}
func (*fixtureApproval) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

func TestCompatibilityGuardedSyntheticGraphLifecycle(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	defer d.Close()
	task, err := d.CreateTask("Synthetic local fixture only", "Record mock results", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)
	graph := d.Exploration(task.ExplorationID)
	var requests, planCalls, workCalls atomic.Int32
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input           []compatItem      `json:"input"`
			Tools           []compatNamespace `json:"tools"`
			MaxOutputTokens *int              `json:"max_output_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.MaxOutputTokens != nil {
			t.Error("unsupported API cap sent")
		}
		requests.Add(1)
		prompt := ""
		for _, item := range payload.Input {
			if item.Role == "user" && strings.HasPrefix(item.Content, "fixture_") {
				prompt = item.Content
				break
			}
		}
		if prompt == "" {
			t.Error("missing synthetic task prompt")
		}
		for _, item := range payload.Input {
			if item.Type == "function_call_output" {
				sse(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":20,"output_tokens":2}}}`)
				return
			}
		}
		name := "fixture_add_intent"
		if prompt == "fixture_worker" {
			name = "fixture_record_fact"
		}
		if len(payload.Tools) != 1 || len(payload.Tools[0].Tools) != 1 || payload.Tools[0].Tools[0].Name != name {
			t.Errorf("unexpected fixture tools: %+v", payload.Tools)
		}
		args := `{"value":"synthetic"}`
		sse(w,
			fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"%s_call","name":"%s","namespace":"artex_fixture"}}`, name, name),
			fmt.Sprintf(`{"type":"response.function_call_arguments.delta","delta":%q}`, args),
			fmt.Sprintf(`{"type":"response.function_call_arguments.done","arguments":%q}`, args),
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":8}}}`)
	}, nil)
	planTool := actool.Build(actool.Spec{Name: "fixture_add_intent", Schema: map[string]any{"type": "object"}, Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		planCalls.Add(1)
		id, err := graph.AddIntent(map[string]any{"summary": "synthetic comparison"}, 0, nil, "fixture")
		if err != nil {
			return actool.Result{}, err
		}
		return actool.Text(fmt.Sprint(id)), nil
	}})
	workTool := actool.Build(actool.Spec{Name: "fixture_record_fact", Schema: map[string]any{"type": "object"}, Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		workCalls.Add(1)
		id, err := graph.AddNode(db.KindFact, map[string]any{"text": "synthetic result OK"}, 0, "confirmed", "fixture", nil)
		if err != nil {
			return actool.Result{}, err
		}
		return actool.Text(fmt.Sprint(id)), nil
	}})
	run := func(prompt string, tool actool.CoreTool, allow bool) {
		t.Helper()
		approval := &fixtureApproval{allow: allow}
		sess := agentcore.NewSession(agentcore.Options{Provider: p, Tools: []actool.CoreTool{tool}, Hooks: approval, PermissionMode: permission.ModeBypass, DisableBackgroundTasks: true, MaxTurns: 3})
		defer sess.Close()
		var terminal error
		for ev, err := range sess.Prompt(t.Context(), prompt) {
			if err != nil {
				terminal = err
			}
			if ev.Terminal != nil {
				terminal = ev.Terminal.Err
			}
		}
		if terminal != nil || approval.seen.Load() != 1 {
			t.Fatalf("session=%s err=%v approvals=%d", prompt, terminal, approval.seen.Load())
		}
	}
	run("fixture_planner", planTool, false)
	if planCalls.Load() != 0 {
		t.Fatal("denied plan tool executed")
	}
	run("fixture_planner", planTool, true)
	run("fixture_worker", workTool, true)
	ready, err := graph.ReadyFrontier(10)
	if err != nil || len(ready) != 1 || planCalls.Load() != 1 || workCalls.Load() != 1 || requests.Load() != 6 {
		t.Fatalf("graph lifecycle: ready=%d err=%v plan=%d work=%d requests=%d", len(ready), err, planCalls.Load(), workCalls.Load(), requests.Load())
	}
}

func TestCompatibilityCancellationBeforeTerminalCannotExecuteTool(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	p, _ := fixtureProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"call_id\":\"a\",\"name\":\"fixture_echo\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{}\"}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"response.function_call_arguments.done\",\"arguments\":\"{}\"}\n\n"))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}, nil)
	fixture := actool.Build(actool.Spec{Name: "fixture_echo", Schema: map[string]any{"type": "object"}, Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		calls.Add(1)
		return actool.Text("synthetic"), nil
	}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := agentcore.NewSession(agentcore.Options{Provider: p, Tools: []actool.CoreTool{fixture}, PermissionMode: permission.ModeBypass, DisableBackgroundTasks: true})
	defer sess.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range sess.Prompt(ctx, "synthetic") {
		}
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("mock stream never started")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled session did not stop")
	}
	if calls.Load() != 0 {
		t.Fatal("cancelled tool call executed")
	}
}
