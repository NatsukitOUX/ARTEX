package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/google/uuid"
)

// TestPhase16ModelDrivenPodmanHTTP is opt-in: it needs disposable PostgreSQL,
// the local Phase 15 images, and a non-loopback address reachable by Podman.
// It uses the same server, runner, proxy, and ingestion implementations as the
// panel, with only the OpenAI Responses endpoint replaced by a scripted model.
//
// The fixture's HTTP tool does not pass its tool-use id to the sandbox call, so
// the tool call/approval edge of the lineage is never recorded: the model's
// prove_goal must be refused and the finding must stay unverifiable.
func TestPhase16ModelDrivenPodmanHTTP(t *testing.T) {
	phase16ModelDrivenPodman(t, false)
}

// TestPhase17DModelDrivenLineagePodman is the same engine-driven task with the
// HTTP tool forwarding its tool-use id, as ARTEX's own sandbox tools do. Every
// lineage edge is then recorded by the production code paths, the database
// verifier accepts the finding and prove_goal closes the goal.
func TestPhase17DModelDrivenLineagePodman(t *testing.T) {
	phase16ModelDrivenPodman(t, true)
}

func phase16ModelDrivenPodman(t *testing.T, forwardToolUse bool) {
	if os.Getenv("ARTEX_PHASE16_E2E") != "1" {
		t.Skip("requires disposable PostgreSQL and rootless Podman")
	}
	skipWithoutDSN(t)
	t.Setenv("ARTEX_DNS_RESOLVERS", "off")
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	t.Setenv("ARTEX_SANDBOX", sandbox.ModeRequired)
	var operations atomic.Int32
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operations.Add(1)
		_, _ = io.WriteString(w, "PHASE16_SYNTHETIC_PROOF")
	}))
	target.Listener = listener
	target.Start()
	defer target.Close()

	root := t.TempDir()
	for _, dir := range []string{filepath.Join(root, "tasks"), filepath.Join(root, "egress-audit")} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewManager(root, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.SetTrafficEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetBool(settingAgentTrafficBinding, true); err != nil {
		t.Fatal(err)
	}
	defer m.pg.SetBool(settingAgentTrafficBinding, false)
	if err := m.SetWorkers(1); err != nil {
		t.Fatal(err)
	}
	backend := sandbox.NewDockerBackend(sandbox.DockerConfig{
		SocketPath: os.Getenv("ARTEX_SANDBOX_TEST_SOCKET"), WorkerImage: sandbox.DefaultWorkerImage,
		ProxyImage: "artex-egress-proxy:phase17d", WorkspaceRoot: filepath.Join(root, "tasks"), HostWorkspaceRoot: filepath.Join(root, "tasks"),
		AuditRoot: filepath.Join(root, "egress-audit"), HostAuditRoot: filepath.Join(root, "egress-audit"),
		TaskNetPrefix: "artex-p16-task-", EgressNet: "artex-p16-egress-net", CaptureEnabled: true,
	})
	ledger, err := sandbox.OpenExecutionStore(filepath.Join(root, "runner-private", "executions.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	runner, err := sandbox.NewDurableRunnerServer("phase16-runner-token", "phase16", backend, ledger)
	if err != nil {
		t.Fatal(err)
	}
	runnerHTTP := httptest.NewServer(runner.Handler())
	defer runnerHTTP.Close()
	client := sandbox.NewClient(runnerHTTP.URL, "phase16-runner-token")
	ctx, cancel := context.WithCancel(t.Context())
	oldSetupOut := setupTokenOut
	setupTokenOut = io.Discard
	defer func() { setupTokenOut = oldSetupOut }()
	previousExecutor := agent.CurrentSandboxExecutor()
	defer agent.SetSandboxExecutor(previousExecutor)
	s := New(ctx, m, t.TempDir(), root, t.TempDir(), WithSandbox(client, sandbox.ModeRequired))
	var cleanupTask *Task
	defer func() {
		stopTestServer(t, s, cancel)
		if cleanupTask != nil {
			_ = backend.Delete(context.Background(), cleanupTask.ID)
			_, _ = m.DeleteTask(cleanupTask.ID, DeleteTaskOptions{})
		}
	}()
	s.applyPasswordVersion(1)
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example"}}
	jwt, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	authReq := httptest.NewRequest(http.MethodPost, "http://artex.local/phase16", nil)
	authReq.Header.Set("Authorization", "Bearer "+jwt)
	cred := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_phase16_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture-account", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	defer m.pg.ExecContext(context.Background(), `DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID)
	profile := &db.ChatGPTPlanModelProfile{Name: "phase16-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture-model"}
	if err := m.pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	on := true
	task, err := m.CreateTaskWithOptions("Phase 16 isolated HTTP", "Prove the synthetic HTTP response", db.TaskCreateOptions{TargetGate: &on})
	if err != nil {
		t.Fatal(err)
	}
	cleanupTask = task
	for _, dir := range []string{filepath.Join(root, "tasks", task.ID), filepath.Join(root, "egress-audit", task.ID)} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Assets().AddOperatorScope(taskID, "ip", ip, "phase16 isolated fixture"); err != nil {
		t.Fatal(err)
	}
	assetID, err := m.Assets().UpsertIP(db.UpsertIPReq{IP: ip, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	goalID, err := task.Store.AddGoal(map[string]any{"text": "The isolated HTTP endpoint returns PHASE16_SYNTHETIC_PROOF"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.CreateInterceptRule("phase16 curl approval", "tool_name", "string", "fixture_http_get", "ask", "approve one isolated GET", 1000, true, false, 0, "deny"); err != nil {
		t.Fatal(err)
	}
	enabled, err := task.interceptor.GetEnabledTools()
	if err != nil {
		t.Fatal(err)
	}
	if err := task.interceptor.SetEnabledTools(append(enabled, "fixture_http_get")); err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	if err := s.authorizeGuardedLocalRun(authReq, runID, profile.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.BindChatGPTPlanRunToTask(ctx, runID, taskID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var proofRejected atomic.Bool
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
				Output string `json:"output"`
			} `json:"input"`
			MaxOutputTokens *int `json:"max_output_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		if payload.MaxOutputTokens != nil || r.Header.Get("Authorization") != "Bearer synthetic-access" {
			t.Error("wire/account mismatch")
		}
		seq := calls.Add(1)
		worker := false
		for _, ns := range payload.Tools {
			for _, tool := range ns.Tools {
				if tool.Name == "fixture_http_get" {
					worker = true
				}
			}
		}
		last := ""
		for _, item := range payload.Input {
			if item.Type == "function_call_output" {
				last = item.CallID
				if strings.HasPrefix(item.CallID, "fixture_prove_goal_") && strings.Contains(item.Output, db.PlanProvenanceBlockedReason) {
					proofRejected.Store(true)
				}
			}
		}
		name, args := "", ""
		if worker {
			switch {
			case strings.HasPrefix(last, "fixture_http_get_"):
				name, args = "fixture_traffic_search", fmt.Sprintf(`{"host":%q}`, ip)
			case strings.HasPrefix(last, "fixture_traffic_search_"):
				rows, err := m.Traffic().Search(ip, 0, 10)
				if err != nil || len(rows) != 1 {
					t.Errorf("captured exchanges=%v err=%v", rows, err)
					http.Error(w, "capture missing", 500)
					return
				}
				intents, err := task.Store.ListByKind(db.KindIntent, 10)
				if err != nil || len(intents) != 1 {
					t.Errorf("intents=%v err=%v", intents, err)
					http.Error(w, "intent missing", 500)
					return
				}
				name = "fixture_report_finding"
				args = fmt.Sprintf(`{"vulnclass":"TEST","name":"Synthetic response","severity":"low","summary":"Synthetic endpoint returned PHASE16_SYNTHETIC_PROOF","intent_id":%d,"asset_ids":[%d],"traffic_refs":[{"traffic_id":%q,"role":"proof"}]}`, intents[0].ID, assetID, rows[0].ID)
			case strings.HasPrefix(last, "fixture_report_finding_"):
				phase9EngineSSE(w, `{"type":"response.output_text.delta","delta":"The captured response is recorded as a finding."}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":16,"output_tokens":8}}}`)
				return
			default:
				name, args = "fixture_http_get", `{}`
			}
		} else {
			var findingNodeID int64
			_ = m.pg.QueryRowContext(r.Context(), `SELECT id FROM exploration_nodes WHERE exploration_id=$1 AND kind='finding' ORDER BY id DESC LIMIT 1`, task.Store.ID()).Scan(&findingNodeID)
			if findingNodeID > 0 && !strings.HasPrefix(last, "fixture_prove_goal_") {
				name, args = "fixture_prove_goal", fmt.Sprintf(`{"goal_id":%d,"evidence_id":%d,"reason":"Verified bound HTTP response contains the fixture marker"}`, goalID, findingNodeID)
			} else if last == "" {
				name, args = "add_intent", fmt.Sprintf(`{"summary":"Request the isolated HTTP endpoint and report its verified response","asset_ids":[%d]}`, assetID)
			} else {
				phase9EngineSSE(w, `{"type":"response.output_text.delta","delta":"Planner round complete."}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":16,"output_tokens":8}}}`)
				return
			}
		}
		callID := fmt.Sprintf("%s_%d", name, seq)
		t.Logf("mock Responses tool_call_id=%s tool=%s", callID, name)
		phase9EngineSSE(w, fmt.Sprintf(`{"type":"response.output_item.added","item":{"type":"function_call","call_id":%q,"name":"%s","namespace":"artex_fixture"}}`, callID, name), fmt.Sprintf(`{"type":"response.function_call_arguments.delta","delta":%q}`, args), fmt.Sprintf(`{"type":"response.function_call_arguments.done","arguments":%q}`, args), `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":8}}}`)
	}))
	defer mock.Close()
	provider, err := s.guardedLocalPlanProviderForTaskFixture(authReq, runID, taskID, mock.URL+"/v1/responses", true)
	if err != nil {
		t.Fatal(err)
	}
	oldResolve := agent.ToolResolve()
	defer agent.SetToolResolve(oldResolve)
	agent.SetToolResolve(func(_ context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
		allow := map[string]bool{"planner:add_intent": true, "planner:prove_goal": true, "worker:traffic_search": true, "worker:report_finding": true}
		out := make([]actool.CoreTool, 0, len(base))
		for _, tool := range base {
			if allow[role+":"+tool.Name()] {
				if tool.Name() == "add_intent" {
					out = append(out, tool)
				} else {
					// These wrappers preserve ARTEX's real tool implementation and schema.
					// Only the fixture-facing name changes for the guarded adapter.
					original := tool
					out = append(out, actool.Build(actool.Spec{Name: "fixture_" + tool.Name(), Schema: tool.InputSchema(), Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
						return original.Call(ctx, in, tc)
					}}))
				}
			}
		}
		if role == "worker" {
			out = append(out, actool.Build(actool.Spec{Name: "fixture_http_get", Schema: map[string]any{"type": "object"}, Run: func(ctx context.Context, _ json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
				if forwardToolUse && tc != nil {
					ctx = agent.WithSandboxToolUse(ctx, tc.ToolUseID)
				}
				resp, err := agent.ExecInSandbox(ctx, []string{"curl", "-fsS", "--max-time", "10", target.URL + "/proof"}, "", 15000, nil)
				if err != nil {
					return actool.Result{}, err
				}
				if resp.ExitCode != 0 {
					return actool.Errorf(fmt.Sprintf("curl exited %d: %s", resp.ExitCode, resp.Stderr)), nil
				}
				return actool.Text(resp.Stdout), nil
			}}))
		}
		return out
	})
	planner := agent.NewPlanner(provider, "fixture-model", root, nil, 100000, 6)
	worker := agent.NewWorker(provider, "fixture-model", root, nil, 100000, 6, m.HostTools()...)
	planner.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	worker.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	s.engine.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return planner, worker })
	s.engine.SetReadiness(func() bool { return true })
	s.engine.Run(ctx, task)
	approvalID := phase10PendingApproval(t, m.pg, task.ID, "fixture_http_get")
	if operations.Load() != 0 {
		t.Fatal("HTTP request ran before human approval")
	}
	if err := task.interceptor.Decide(approvalID, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(40 * time.Second)
	for !proofRejected.Load() && (!forwardToolUse || m.TaskStatus(task.ID) != "done") {
		select {
		case <-deadline:
			t.Fatalf("task did not reach its expected proof outcome: status=%s calls=%d operations=%d rejected=%v", m.TaskStatus(task.ID), calls.Load(), operations.Load(), proofRejected.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if forwardToolUse == proofRejected.Load() {
		t.Fatalf("prove_goal rejected=%v with tool call edge recorded=%v", proofRejected.Load(), forwardToolUse)
	}
	s.engine.Pause(task.ID, agent.AbortPausedOnReload)
	if operations.Load() != 1 {
		t.Fatalf("target operations=%d, want one", operations.Load())
	}
	rows, err := m.Traffic().Search(ip, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("exchanges=%v err=%v", rows, err)
	}
	owner, scoped, err := m.Traffic().ScopedOwner(ctx, rows[0].ID)
	if err != nil || !scoped || !owner.Complete || owner.TaskID != task.ID {
		t.Fatalf("verified owner=%+v scoped=%v err=%v", owner, scoped, err)
	}
	reqBytes, respBytes, err := m.Traffic().Get(rows[0].ID)
	if err != nil || !strings.Contains(reqBytes, "/proof") || !strings.Contains(respBytes, "PHASE16_SYNTHETIC_PROOF") {
		t.Fatalf("captured pair req=%q resp=%q err=%v", reqBytes, respBytes, err)
	}
	var findingID, nodeID int64
	if err := m.pg.QueryRowContext(ctx, `SELECT f.id, f.node_id FROM findings f WHERE f.task_id=$1 ORDER BY f.id DESC LIMIT 1`, taskID).Scan(&findingID, &nodeID); err != nil {
		t.Fatal(err)
	}
	if findingID <= 0 || nodeID <= 0 {
		t.Fatalf("finding=%d node=%d", findingID, nodeID)
	}
	finding, err := m.pg.GetFinding(findingID)
	if err != nil || finding == nil {
		t.Fatalf("finding=%+v err=%v", finding, err)
	}
	bindings, err := m.pg.GetFindingTraffic(ctx, findingID)
	if err != nil || bindings == nil || len(bindings.Bindings) != 1 || bindings.Bindings[0].Snapshot.SourceTrafficID != rows[0].ID {
		t.Fatalf("finding binding=%+v err=%v", bindings, err)
	}
	var executionID, actor, savedRun string
	if err := m.pg.QueryRowContext(ctx, `SELECT execution_id,actor_subject,run_id FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, taskID).Scan(&executionID, &actor, &savedRun); err != nil {
		t.Fatal(err)
	}
	receipt, err := client.Execution(ctx, task.ID, executionID)
	if err != nil || receipt.State != "completed" || receipt.WorkerID == "" || receipt.ProxyID == "" || receipt.BackendExecutionID == "" || receipt.ResponseDigest == "" || actor != "ARTEX" || savedRun != runID.String() {
		t.Fatalf("runner admission/receipt=%+v actor=%s run=%s err=%v", receipt, actor, savedRun, err)
	}
	t.Logf("durable admission task=%s runner_execution=%s worker=%s proxy=%s backend_execution=%s request_sha256=%s response_sha256=%s", task.ID, executionID, receipt.WorkerID, receipt.ProxyID, receipt.BackendExecutionID, receipt.RequestDigest, receipt.ResponseDigest)
	if _, err := client.StartExecution(ctx, task.ID, executionID, sandbox.ExecRequest{Argv: []string{"curl", "-fsS", "--max-time", "10", target.URL + "/proof"}, Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"}}); err == nil {
		t.Fatal("completed execution replayed")
	}
	binding := bindings.Bindings[0]
	if binding.ID <= 0 || binding.Snapshot.ReqHash == "" || binding.Snapshot.RespHash == "" {
		t.Fatalf("binding lacks persisted integrity metadata: %+v", binding)
	}
	goal, err := task.Store.GetNode(goalID)
	if err != nil || goal == nil || (goal.State == "met") != forwardToolUse {
		t.Fatalf("goal state does not follow lineage (complete=%v): goal=%+v err=%v", forwardToolUse, goal, err)
	}
	lineageComplete, err := m.pg.FindingPlanLineageComplete(ctx, findingID)
	if err != nil || lineageComplete != forwardToolUse {
		t.Fatalf("lineage complete=%v want %v err=%v", lineageComplete, forwardToolUse, err)
	}
	capture, recorded, err := m.pg.ChatGPTPlanExecutionCapture(ctx, rows[0].ID)
	if err != nil || !recorded || capture.ExecutionID != owner.ExecutionID || owner.ExecutionID == "" || capture.Digest != owner.Digest {
		t.Fatalf("exchange is not linked to its execution: capture=%+v owner=%+v err=%v", capture, owner, err)
	}
	if admitted, err := m.pg.ChatGPTPlanRunnerAdmission(ctx, capture.TaskID, capture.IntentID); err != nil || admitted != capture.ExecutionID {
		t.Fatalf("capture execution %s is not the admitted execution %q: %v", capture.ExecutionID, admitted, err)
	}
	var sessions, calls17 int
	if err := m.pg.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM chatgpt_plan_execution_sessions WHERE execution_id=$1::uuid AND exclusive AND sealed),
 (SELECT count(*) FROM chatgpt_plan_action_calls WHERE task_id=$2 AND intent_id=$3 AND approval_id=$4)`, capture.ExecutionID, capture.TaskID, capture.IntentID, approvalID).Scan(&sessions, &calls17); err != nil {
		t.Fatal(err)
	}
	wantCalls := 0
	if forwardToolUse {
		wantCalls = 1
	}
	if sessions != 1 || calls17 != wantCalls {
		t.Fatalf("sealed sessions=%d tool-call edges=%d, want 1 and %d", sessions, calls17, wantCalls)
	}
	if !forwardToolUse {
		if finding.VerificationStatus == db.VerificationVerified {
			t.Fatal("incomplete lineage verified finding")
		}
		if err := m.pg.SetFindingVerification(findingID, db.VerificationVerified, 3, "synthetic quote"); err == nil {
			t.Fatal("incomplete lineage promotion accepted")
		}
	} else {
		if status, note := s.assessFindingVerification(ctx, findingID, 3, []string{"PHASE16_SYNTHETIC_PROOF"}); status != db.VerificationVerified {
			t.Fatalf("server verifier rejected complete lineage: %s %s", status, note)
		}
		if err := m.pg.SetFindingVerification(findingID, db.VerificationVerified, 3, "PHASE16_SYNTHETIC_PROOF"); err != nil {
			t.Fatalf("complete lineage could not be stored as verified: %v", err)
		}
	}
	var approvedStatus string
	if err := m.pg.QueryRowContext(ctx, `SELECT status FROM intercept_pending WHERE id=$1 AND task_id=$2`, approvalID, task.ID).Scan(&approvedStatus); err != nil || approvedStatus != "allowed" {
		t.Fatalf("approval status=%q err=%v", approvedStatus, err)
	}
	taskB, err := m.CreateTaskWithOptions("Phase 16 cross-task denial", "Cannot bind Task A evidence", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteTask(taskB.ID, DeleteTaskOptions{})
	taskBID, err := strconv.ParseInt(taskB.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.taskAgentEvidenceStore(taskB.ID).Record(ctx, db.RecordFindingInput{
		TaskID: taskBID, ExplorationID: taskB.Store.ID(), Worker: "phase16-cross-task", VulnClass: "TEST",
		Name: "Invalid borrowed proof", Severity: "low", Summary: "must not register",
	}, []db.TrafficRef{{TrafficID: rows[0].ID, Role: "proof"}})
	if err == nil {
		t.Fatal("Task B bound Task A's scoped exchange")
	}
	var borrowedFindings int
	if err := m.pg.QueryRowContext(ctx, `SELECT count(*) FROM findings WHERE task_id=$1`, taskBID).Scan(&borrowedFindings); err != nil || borrowedFindings != 0 {
		t.Fatalf("cross-task transaction left %d findings: %v", borrowedFindings, err)
	}
	secrets, err := client.Exec(ctx, task.ID, sandbox.ExecRequest{Argv: []string{"bash", "-c", "env | grep -E 'ARTEX_INGEST|OPENAI_API_KEY|CHATGPT|OAUTH|synthetic-access'"}, Workdir: "/workspace", TimeoutMS: 10000, ScopeCIDRs: []string{ip + "/32"}})
	if err != nil || secrets.ExitCode == 0 || secrets.Stdout != "" {
		t.Fatalf("worker received capture or OAuth credential: %+v %v", secrets, err)
	}
	denied, err := client.Exec(ctx, task.ID, sandbox.ExecRequest{Argv: []string{"curl", "-fsS", "-m", "5", "http://192.0.2.1/denied"}, Workdir: "/workspace", TimeoutMS: 10000, ScopeCIDRs: []string{ip + "/32"}})
	if err != nil || denied.ExitCode == 0 {
		t.Fatalf("out-of-scope request succeeded: %+v %v", denied, err)
	}
	if deniedRows, err := m.Traffic().Search("192.0.2.1", 0, 10); err != nil || len(deniedRows) != 0 {
		t.Fatalf("denied destination produced evidence: %+v %v", deniedRows, err)
	}
	if operations.Load() != 1 {
		t.Fatalf("negative probes reached target: operations=%d", operations.Load())
	}
	if _, err := task.Store.GetNode(goalID); err != nil {
		t.Fatal(err)
	}
	t.Logf("task=%s finding_node=%d finding=%d approval=%d exchange=%s binding=%d req_sha256=%s resp_sha256=%s operations=%d", task.ID, nodeID, findingID, approvalID, rows[0].ID, binding.ID, binding.Snapshot.ReqHash, binding.Snapshot.RespHash, operations.Load())
}
