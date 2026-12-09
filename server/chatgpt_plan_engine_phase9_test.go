package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/google/uuid"
)

type phase9CountingProvider struct {
	inner llm.Provider
	calls atomic.Int32
}

func (p *phase9CountingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.calls.Add(1)
	return p.inner.Stream(ctx, req)
}
func (p *phase9CountingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls.Add(1)
	return p.inner.Complete(ctx, req)
}

func TestChatGPTPlanRealEngineSyntheticLifecycle(t *testing.T) {
	skipWithoutDSN(t)
	t.Setenv("ARTEX_SANDBOX", sandbox.ModeRequired)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.SetWorkers(1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	oldSetupOut := setupTokenOut
	setupTokenOut = io.Discard
	defer func() { setupTokenOut = oldSetupOut }()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	defer stopTestServer(t, s, cancel)
	s.applyPasswordVersion(1)
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example"}}
	jwt, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://artex.local/phase9", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)
	cred := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_phase9_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture-account", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	defer m.pg.ExecContext(context.Background(), `DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID)
	profile := &db.ChatGPTPlanModelProfile{Name: "phase9-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture-model"}
	if err := m.pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	on := true
	task, err := m.CreateTaskWithOptions("Synthetic local fixture", "Record the synthetic observation", db.TaskCreateOptions{TargetGate: &on})
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteTask(task.ID, DeleteTaskOptions{})
	// This rule is persisted in the disposable database and evaluated by the
	// task's production interceptor. The worker must wait for a human decision
	// before the synthetic graph-writing tool can run.
	if _, err := m.pg.CreateInterceptRule("phase9 synthetic graph approval", "tool_name", "string", "fixture_record_fact", "ask", "approve synthetic observation", 1000, true, false, 0, "deny"); err != nil {
		t.Fatal(err)
	}
	enabled, err := task.interceptor.GetEnabledTools()
	if err != nil {
		t.Fatal(err)
	}
	if err := task.interceptor.SetEnabledTools(append(enabled, "fixture_record_fact")); err != nil {
		t.Fatal(err)
	}
	goalID, err := task.Store.AddGoal(map[string]any{"text": "Record the synthetic observation"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var requests, writes atomic.Int32
	// This real task guard must reject a local HTTP target that the operator
	// did not add to scope. No request is sent to that target.
	guardCtx := intercept.WithTaskContext(ctx, task.ID, "worker", nil)
	guardCtx = intercept.WithTargetScope(guardCtx, task.targetScope(0))
	if blocked, _, _ := task.Guard.Hooks().PreToolUse(guardCtx, "WebFetch", []byte(`{"url":"http://127.0.0.1:9/"}`)); !blocked {
		t.Fatal("out-of-scope WebFetch was admitted")
	}
	// The same production hook and interceptor reject a denied tool call. A
	// pending decision blocks the caller; a decision on that row cannot execute
	// the graph mutation after the denial.
	deniedResult := make(chan bool, 1)
	go func() {
		blocked, _, _ := task.Guard.Hooks().PreToolUse(guardCtx, "fixture_record_fact", []byte(`{}`))
		deniedResult <- blocked
	}()
	denialID := phase10PendingApproval(t, m.pg, task.ID, "fixture_record_fact")
	if writes.Load() != 0 {
		t.Fatal("synthetic graph write ran while denial was pending")
	}
	if err := task.interceptor.Decide(denialID, false, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	select {
	case blocked := <-deniedResult:
		if !blocked {
			t.Fatal("denied synthetic graph tool was admitted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("denied tool call did not unblock")
	}
	cancelCtx, cancelPending := context.WithCancel(guardCtx)
	cancelledResult := make(chan bool, 1)
	go func() {
		blocked, _, _ := task.Guard.Hooks().PreToolUse(cancelCtx, "fixture_record_fact", []byte(`{}`))
		cancelledResult <- blocked
	}()
	cancelledID := phase10PendingApproval(t, m.pg, task.ID, "fixture_record_fact")
	cancelPending()
	select {
	case blocked := <-cancelledResult:
		if !blocked || writes.Load() != 0 {
			t.Fatal("cancelled tool call was admitted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled approval did not unblock")
	}
	if err := task.interceptor.Decide(cancelledID, true, "ARTEX", "127.0.0.1"); !errors.Is(err, intercept.ErrAlreadyDecided) {
		t.Fatalf("late approval after cancellation: %v", err)
	}
	runID := uuid.New()
	if err := s.authorizeGuardedLocalRun(req, runID, profile.ID, true); err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.BindChatGPTPlanRunToTask(ctx, runID, taskID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Tools []struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"tools"`
			Input []struct {
				Type string `json:"type"`
			} `json:"input"`
			MaxOutputTokens *int `json:"max_output_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.MaxOutputTokens != nil || r.Header.Get("Authorization") != "Bearer synthetic-access" {
			t.Error("wire or account mismatch")
		}
		requests.Add(1)
		for _, item := range payload.Input {
			if item.Type == "function_call_output" {
				phase9EngineSSE(w, `{"type":"response.output_text.delta","delta":"OK"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":16,"output_tokens":2}}}`)
				return
			}
		}
		name, args := "add_intent", `{"summary":"Record a harmless fixture observation for the task goal"}`
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				if tool.Name == "fixture_record_fact" {
					name, args = "fixture_record_fact", `{}`
				}
				if tool.Name == "fixture_complete_goal" {
					name, args = "fixture_complete_goal", `{}`
				}
			}
		}
		// The planner's first round has no fact yet; its later round can close
		// the synthetic goal after the worker writes the graph result.
		var facts int
		_ = m.pg.QueryRowContext(r.Context(), `SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='fact' AND state='confirmed'`, task.Store.ID()).Scan(&facts)
		if name == "fixture_complete_goal" && facts == 0 {
			name, args = "add_intent", `{"summary":"Record a harmless fixture observation for the task goal"}`
		}
		phase9EngineSSE(w, fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":"function_call","call_id":"%s_%d","name":"%s","namespace":"artex_fixture"}}`, name, requests.Load(), name), fmt.Sprintf(`{"type":"response.function_call_arguments.delta","delta":%q}`, args), fmt.Sprintf(`{"type":"response.function_call_arguments.done","arguments":%q}`, args), `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":8}}}`)
	}))
	defer mock.Close()
	if _, err := s.guardedLocalPlanProviderForTaskFixture(req, runID, taskID+1, mock.URL+"/v1/responses", true); !errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("another task reused consent: %v", err)
	}
	provider, err := s.guardedLocalPlanProviderForTaskFixture(req, runID, taskID, mock.URL+"/v1/responses", true)
	if err != nil {
		t.Fatal(err)
	}
	oldResolve := agent.ToolResolve()
	defer agent.SetToolResolve(oldResolve)
	agent.SetToolResolve(func(_ context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
		if role == "worker" {
			return []actool.CoreTool{actool.Build(actool.Spec{Name: "fixture_record_fact", Schema: map[string]any{"type": "object"}, Run: func(_ context.Context, _ json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
				for _, entry := range append(os.Environ(), tc.Env...) {
					if strings.Contains(entry, "synthetic-access") {
						t.Error("OAuth token reached tool environment")
					}
				}
				writes.Add(1)
				_, err := task.Store.AddNode(db.KindFact, map[string]any{"summary": "synthetic observation"}, 0, "confirmed", "fixture", nil)
				if err != nil {
					return actool.Result{}, err
				}
				return actool.Text("synthetic result"), nil
			}})}
		}
		out := []actool.CoreTool{}
		for _, tool := range base {
			if role == "planner" && tool.Name() == "add_intent" {
				out = append(out, tool)
			}
		}
		if role == "planner" {
			out = append(out, actool.Build(actool.Spec{Name: "fixture_complete_goal", Schema: map[string]any{"type": "object"}, Run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
				if err := task.Store.SetNodeState(goalID, "met"); err != nil {
					return actool.Result{}, err
				}
				task.Notify()
				return actool.Text("synthetic goal met"), nil
			}}))
		}
		return out
	})
	stub := &stubSandboxClient{health: sandbox.HealthResponse{OK: true, Docker: true}}
	prevExecutor := agent.CurrentSandboxExecutor()
	defer agent.SetSandboxExecutor(prevExecutor)
	agent.SetSandboxExecutor(&agent.SandboxExecutor{Mode: sandbox.ModeRequired, Runner: stub})
	s.engine.SetSandbox(stub, sandbox.ModeRequired, t.TempDir())
	counted := &phase9CountingProvider{inner: provider}
	planner := agent.NewPlanner(counted, "fixture-model", m.dir, nil, 100000, 3)
	worker := agent.NewWorker(counted, "fixture-model", m.dir, nil, 100000, 3)
	s.engine.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return planner, worker })
	s.engine.SetReadiness(func() bool { return true })
	s.engine.Run(ctx, task)
	approvalID := phase10PendingApproval(t, m.pg, task.ID, "fixture_record_fact")
	// The pending approval is durable: a fresh process connection still sees it
	// as pending before the operator decides. Recovery must not auto-approve it.
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	var recoveredStatus string
	if err := recovered.QueryRowContext(ctx, `SELECT status FROM intercept_pending WHERE id=$1 AND task_id=$2`, approvalID, task.ID).Scan(&recoveredStatus); err != nil {
		_ = recovered.Close()
		t.Fatal(err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if recoveredStatus != "pending" {
		t.Fatalf("restart connection saw approval status %q", recoveredStatus)
	}
	if writes.Load() != 0 {
		t.Fatal("synthetic graph write ran before approval")
	}
	if err := task.interceptor.Decide(approvalID, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(12 * time.Second)
	for m.TaskStatus(task.ID) != "done" {
		select {
		case <-deadline:
			t.Fatalf("task did not finish: status=%s requests=%d writes=%d", m.TaskStatus(task.ID), requests.Load(), writes.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if writes.Load() != 1 || requests.Load() < 6 {
		t.Fatalf("lifecycle requests=%d writes=%d", requests.Load(), writes.Load())
	}
	stub.mu.Lock()
	sandboxExecs := len(stub.execs)
	stub.mu.Unlock()
	if sandboxExecs != 0 {
		t.Fatalf("shell escaped fixture: sandbox execs=%d", sandboxExecs)
	}
	modelReq := llm.CompletionRequest{Messages: []llm.Message{llm.UserText("Say exactly OK.")}}
	before := requests.Load()
	otherTaskCtx := intercept.WithTargetScope(ctx, phase10OtherTaskScope(taskID+1))
	if _, _, _, err := provider.Complete(otherTaskCtx, modelReq); err == nil || requests.Load() != before {
		t.Fatalf("bound provider accepted another task context: err=%v requests=%d", err, requests.Load())
	}
	// The same account-bound provider must fail closed on a later task after
	// consent is revoked. The authoritative resolver has no API-key path.
	if err := m.pg.RevokeChatGPTPlanRun(ctx, runID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	boundCtx := intercept.WithTargetScope(ctx, task.targetScope(0))
	if _, _, _, err := provider.Complete(boundCtx, modelReq); err == nil || requests.Load() != before {
		t.Fatalf("revoked consent reached mock server: err=%v requests=%d", err, requests.Load())
	}
	beforeCalls := counted.calls.Load()
	denied, err := m.CreateTaskWithOptions("Revoked synthetic fixture", "No model request may reach the mock server", db.TaskCreateOptions{TargetGate: &on})
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteTask(denied.ID, DeleteTaskOptions{})
	if _, err := denied.Store.AddGoal(map[string]any{"text": "No model request may reach the mock server"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	s.engine.Run(ctx, denied)
	deadline = time.After(4 * time.Second)
	for counted.calls.Load() == beforeCalls {
		select {
		case <-deadline:
			t.Fatal("revoked task never reached guarded provider")
		case <-time.After(25 * time.Millisecond):
		}
	}
	s.engine.Pause(denied.ID, errors.New("fixture stop"))
	if requests.Load() != before {
		t.Fatalf("revoked consent reached mock server: before=%d after=%d", before, requests.Load())
	}
	if frontier, err := denied.Store.ReadyFrontier(10); err != nil || len(frontier) != 0 {
		t.Fatalf("revoked task dispatched intent: %d %v", len(frontier), err)
	}
}

func phase10OtherTaskScope(taskID int64) intercept.TargetScope {
	return intercept.TargetScope{TaskID: strconv.FormatInt(taskID, 10), Enabled: func() bool { return true }}
}

func phase10PendingApproval(t *testing.T, pg *db.DB, taskID, toolName string) int64 {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		var id int64
		if err := pg.QueryRowContext(t.Context(), `SELECT id FROM intercept_pending WHERE task_id=$1 AND tool_name=$2 AND status='pending' ORDER BY id LIMIT 1`, taskID, toolName).Scan(&id); err == nil {
			return id
		}
		select {
		case <-deadline:
			t.Fatalf("pending approval for %s on task %s was not recorded", toolName, taskID)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func phase9EngineSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
	}
}
