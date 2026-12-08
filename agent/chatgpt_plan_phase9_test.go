package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

func phase9SSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
	}
}

// Test-only adapter admission keeps shell/scanner tools out of the request.
// The Planner and Worker below are the production implementations.
func TestChatGPTPlanRealPlannerWorkerLocalGraph(t *testing.T) {
	requireSandboxForTest(t)
	d := testDB(t)
	defer d.Close()
	task, err := d.CreateTask("Synthetic local fixture only", "Record the mock observation", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)
	graph := d.Exploration(task.ExplorationID)
	if _, err := graph.AddGoal(map[string]any{"text": "Record the mock observation"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	var requests, writes atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Tools []struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"tools"`
			Input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			} `json:"input"`
			MaxOutputTokens *int `json:"max_output_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.MaxOutputTokens != nil {
			t.Error("unsupported output cap sent")
		}
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				if tool.Name == "Bash" || strings.HasPrefix(tool.Name, "run_") {
					t.Errorf("unsafe tool declared: %s", tool.Name)
				}
			}
		}
		requests.Add(1)
		for _, item := range payload.Input {
			if item.Type == "function_call_output" {
				phase9SSE(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":20,"output_tokens":2}}}`)
				return
			}
		}
		name, args := "add_intent", `{"summary":"Record a synthetic fixture observation for the task goal"}`
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				if tool.Name == "fixture_record_fact" {
					name, args = "fixture_record_fact", `{}`
				}
			}
		}
		phase9SSE(w,
			fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"%s_call","name":"%s","namespace":"artex_fixture"}}`, name, name),
			fmt.Sprintf(`{"type":"response.function_call_arguments.delta","delta":%q}`, args),
			fmt.Sprintf(`{"type":"response.function_call_arguments.done","arguments":%q}`, args),
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":8}}}`)
	}))
	defer mock.Close()
	provider, err := chatgptplan.NewCompatibilityProvider(chatgptplan.CompatibilityConfig{
		ResponsesURL: mock.URL + "/v1/responses", LocalGraphFixture: true,
		Grant: chatgptplan.PrototypeGrant{AccountID: 1, OwnerSubject: "fixture", ActorSubject: "fixture", Consent: true, Scopes: "resource.invoke " + chatgptplan.PlanScope, Model: "fixture-model"},
		Token: func(context.Context, int64, bool) (string, error) { return "synthetic-token", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	old := ToolResolve()
	t.Cleanup(func() { SetToolResolve(old) })
	SetToolResolve(func(_ context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
		if role == "worker" {
			return []actool.CoreTool{actool.Build(actool.Spec{Name: "fixture_record_fact", Schema: map[string]any{"type": "object"}, Run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
				writes.Add(1)
				_, err := graph.AddNode(db.KindFact, map[string]any{"summary": "synthetic observation"}, 0, "confirmed", "fixture", nil)
				if err != nil {
					return actool.Result{}, err
				}
				return actool.Text("synthetic result"), nil
			}})}
		}
		for _, tool := range base {
			if role == "planner" && tool.Name() == "add_intent" {
				return []actool.CoreTool{tool}
			}
		}
		return []actool.CoreTool{}
	})
	planner := NewPlanner(provider, "fixture-model", t.TempDir(), nil, 100000, 3)
	if _, _, err := planner.Plan(t.Context(), task.ID, nil, graph, "Record the mock observation", nil, nil, nil); err != nil {
		var api *chatgptplan.APIError
		if errors.As(err, &api) {
			t.Fatalf("planner provider error kind=%s shape=%s", api.Kind, api.BodyShape)
		}
		t.Fatal(err)
	}
	frontier, err := graph.ReadyFrontier(10)
	if err != nil || len(frontier) != 1 {
		t.Fatalf("planner frontier=%d err=%v", len(frontier), err)
	}
	worker := NewWorker(provider, "fixture-model", t.TempDir(), nil, 100000, 3)
	if _, _, err := worker.Execute(t.Context(), "work#1", task.ID, nil, graph, frontier[0], nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if requests.Load() < 4 || writes.Load() != 1 {
		t.Fatalf("requests=%d writes=%d", requests.Load(), writes.Load())
	}
	var facts int
	if err := d.QueryRow(`SELECT COUNT(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='fact'`, graph.ID()).Scan(&facts); err != nil || facts < 1 {
		t.Fatalf("facts=%d err=%v", facts, err)
	}
}

var _ llm.Provider = (*chatgptplan.CompatibilityProvider)(nil)
