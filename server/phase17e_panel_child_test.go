package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/faultpoint"
	"github.com/Autumn-27/artex/sandbox"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

// p17eChildConfig is handed to a panel process by the harness.
type p17eChildConfig struct {
	Root        string `json:"root"`
	Mode        string `json:"mode"` // "start" creates and runs the task; "recover" restarts on the persisted state
	RunnerURL   string `json:"runner_url"`
	RunnerToken string `json:"runner_token"`
	MockURL     string `json:"mock_url"`
	TargetURL   string `json:"target_url"`
	TargetIP    string `json:"target_ip"`
	// Barrier names the fault point at which this process stops and waits to
	// be killed. BarrierDetail narrows it to one tool.
	Barrier       string `json:"barrier"`
	BarrierDetail string `json:"barrier_detail"`
	// NoResume starts a recovered panel without asking it to resume the task.
	NoResume bool `json:"no_resume"`
	// StateRoot is where the task state file lives when this panel uses a data
	// directory of its own (a second panel on the same database).
	StateRoot string `json:"state_root"`
}

type p17eState struct {
	TaskID  int64  `json:"task_id"`
	RunID   string `json:"run_id"`
	AssetID int64  `json:"asset_id"`
	GoalID  int64  `json:"goal_id"`
}

type p17eReady struct {
	PID           int    `json:"pid"`
	URL           string `json:"url"`
	JWT           string `json:"jwt"`
	ProviderError string `json:"provider_error"`
	TaskLoaded    bool   `json:"task_loaded"`
	TaskPaused    bool   `json:"task_paused"`
}

type p17eResume struct {
	PID          int                `json:"pid"`
	Attempt      int                `json:"attempt"`
	Error        string             `json:"error"`
	Report       PlanReconciliation `json:"report"`
	GenericError string             `json:"generic_error"`
}

func p17eWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// TestPhase17EPanelChild is not a test. It is the ARTEX panel run as its own
// operating-system process by TestPhase17ERestartCheckpoints: the same Manager,
// Server, Engine, interceptor, traffic index and evidence store as cmd/artex,
// started the same way, with the three things the shipped binary deliberately
// lacks: the guarded Plan provider seam pointed at a mock Responses server, the
// fixture tool set, and a fault-point handler that stops the process at a named
// boundary so the harness can SIGKILL it there.
func TestPhase17EPanelChild(t *testing.T) {
	raw := os.Getenv("ARTEX_P17E_CHILD")
	if raw == "" {
		t.Skip("panel process helper of TestPhase17ERestartCheckpoints")
	}
	var cfg p17eChildConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	root := cfg.Root
	ctl := filepath.Join(root, "ctl")
	if err := os.MkdirAll(ctl, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	t.Setenv("ARTEX_SANDBOX", sandbox.ModeRequired)

	var barrier sync.Once
	var seen sync.Map
	faultpoint.Set(func(name, detail string) {
		if _, dup := seen.LoadOrStore(name+"|"+detail, true); !dup {
			_ = os.WriteFile(filepath.Join(ctl, fmt.Sprintf("seen-%d-%s-%s", pid, name, detail)), nil, 0o600)
		}
		if name != cfg.Barrier || (cfg.BarrierDetail != "" && detail != cfg.BarrierDetail) {
			return
		}
		barrier.Do(func() {
			_ = os.WriteFile(filepath.Join(ctl, fmt.Sprintf("barrier-%d", pid)), []byte(name+" "+detail), 0o600)
		})
		select {} // held here until the harness kills the process
	})

	for _, dir := range []string{filepath.Join(root, "tasks"), filepath.Join(root, "egress-audit"), filepath.Join(root, "skills"), filepath.Join(root, "keys")} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(dir, 0o777)
	}
	m, err := NewManager(root, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetTrafficEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.SetBool(settingAgentTrafficBinding, true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetWorkers(1); err != nil {
		t.Fatal(err)
	}
	client := sandbox.NewClient(cfg.RunnerURL, cfg.RunnerToken)
	ctx, cancel := context.WithCancel(context.Background())
	setupTokenOut = io.Discard
	// New restores persisted task runtimes exactly as the panel does at startup.
	s := New(ctx, m, filepath.Join(root, "skills"), root, filepath.Join(root, "keys"), WithSandbox(client, sandbox.ModeRequired))
	s.applyPasswordVersion(1)
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example"}}
	s.planReplaySafeExtra = map[string]bool{"fixture_http_get": true, "fixture_traffic_search": true}
	jwt, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	authReq := httptest.NewRequest(http.MethodPost, "http://artex.local/phase17e", nil)
	authReq.Header.Set("Authorization", "Bearer "+jwt)
	api := httptest.NewServer(s.Handler())

	stateRoot := cfg.StateRoot
	if stateRoot == "" {
		stateRoot = root
	}
	statePath := filepath.Join(stateRoot, "p17e-state.json")
	var state p17eState
	var task *Task
	if cfg.Mode == "start" {
		cred := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_phase17e_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture-account", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
		if err := m.pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
			t.Fatal(err)
		}
		profile := &db.ChatGPTPlanModelProfile{Name: "phase17e-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture-model"}
		if err := m.pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
			t.Fatal(err)
		}
		on := true
		task, err = m.CreateTaskWithOptions("Phase 17E restart checkpoint", "Prove the synthetic HTTP response", db.TaskCreateOptions{TargetGate: &on})
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{filepath.Join(root, "tasks", task.ID), filepath.Join(root, "egress-audit", task.ID)} {
			if err := os.MkdirAll(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(dir, 0o777)
		}
		state.TaskID, _ = strconv.ParseInt(task.ID, 10, 64)
		if _, err := m.Assets().AddOperatorScope(state.TaskID, "ip", cfg.TargetIP, "phase17e isolated fixture"); err != nil {
			t.Fatal(err)
		}
		if state.AssetID, err = m.Assets().UpsertIP(db.UpsertIPReq{IP: cfg.TargetIP, TaskID: state.TaskID}); err != nil {
			t.Fatal(err)
		}
		if state.GoalID, err = task.Store.AddGoal(map[string]any{"text": "The isolated HTTP endpoint returns PHASE16_SYNTHETIC_PROOF"}, "fixture"); err != nil {
			t.Fatal(err)
		}
		var rules int
		if err := m.pg.QueryRowContext(ctx, `SELECT count(*) FROM intercept_rules WHERE name='phase17e curl approval'`).Scan(&rules); err != nil {
			t.Fatal(err)
		}
		if rules == 0 {
			if _, err := m.pg.CreateInterceptRule("phase17e curl approval", "tool_name", "string", "fixture_http_get", "ask", "approve one isolated GET", 1000, true, false, 0, "deny"); err != nil {
				t.Fatal(err)
			}
		}
		enabled, err := task.interceptor.GetEnabledTools()
		if err != nil {
			t.Fatal(err)
		}
		has := false
		for _, name := range enabled {
			has = has || name == "fixture_http_get"
		}
		if !has {
			if err := task.interceptor.SetEnabledTools(append(enabled, "fixture_http_get")); err != nil {
				t.Fatal(err)
			}
		}
		runID := uuid.New()
		if err := s.authorizeGuardedLocalRun(authReq, runID, profile.ID, true); err != nil {
			t.Fatal(err)
		}
		if err := m.pg.BindChatGPTPlanRunToTask(ctx, runID, state.TaskID, "ARTEX", 1); err != nil {
			t.Fatal(err)
		}
		state.RunID = runID.String()
		p17eWriteJSON(t, statePath, state)
	} else {
		rawState, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rawState, &state); err != nil {
			t.Fatal(err)
		}
		task, _ = m.Task(strconv.FormatInt(state.TaskID, 10))
	}
	runID := uuid.MustParse(state.RunID)
	ready := p17eReady{PID: pid, URL: api.URL, JWT: jwt, TaskLoaded: task != nil}
	if task != nil {
		ready.TaskPaused = task.lifecycleSnapshot().Paused
	}

	// The provider seam takes exclusive ownership of the task for this process
	// and returns the provider wrapped in the continuation journal.
	provider, providerErr := s.guardedLocalPlanProviderForTaskFixture(authReq, runID, state.TaskID, cfg.MockURL+"/v1/responses", true)
	if providerErr != nil {
		ready.ProviderError = providerErr.Error()
	}
	if providerErr == nil && task != nil {
		agent.SetToolResolve(func(_ context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
			allow := map[string]bool{"planner:add_intent": true, "planner:prove_goal": true, "worker:traffic_search": true, "worker:report_finding": true}
			out := make([]actool.CoreTool, 0, len(base))
			for _, tool := range base {
				if !allow[role+":"+tool.Name()] {
					continue
				}
				if tool.Name() == "add_intent" {
					out = append(out, tool)
					continue
				}
				// ARTEX's own tool and schema under the fixture-facing name.
				original := tool
				out = append(out, actool.Build(actool.Spec{Name: "fixture_" + tool.Name(), Schema: tool.InputSchema(), Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
					return original.Call(ctx, in, tc)
				}}))
			}
			if role == "worker" {
				out = append(out, actool.Build(actool.Spec{Name: "fixture_http_get", Schema: map[string]any{"type": "object"}, Run: func(ctx context.Context, _ json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
					if tc != nil {
						ctx = agent.WithSandboxToolUse(ctx, tc.ToolUseID)
					}
					resp, err := agent.ExecInSandbox(ctx, []string{"curl", "-fsS", "--max-time", "60", cfg.TargetURL}, "", 70000, nil)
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
		// Conversations are persisted the way the panel persists them.
		tx := transcript.NewStore(filepath.Join(root, "transcripts"))
		planner := agent.NewPlanner(provider, "fixture-model", root, tx, 100000, 6)
		worker := agent.NewWorker(provider, "fixture-model", root, tx, 100000, 6, m.HostTools()...)
		planner.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
		worker.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
		s.engine.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return planner, worker })
		s.engine.SetReadiness(func() bool { return true })
	}
	p17eWriteJSON(t, filepath.Join(ctl, fmt.Sprintf("ready-%d.json", pid)), ready)

	attempt := 0
	resume := func() {
		attempt++
		out := p17eResume{PID: pid, Attempt: attempt}
		rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
		report, err := s.resumeGuardedPlanTask(authReq.WithContext(rctx), runID, state.TaskID)
		rcancel()
		out.Report = report
		if err != nil {
			out.Error = err.Error()
			// The ordinary task control must not be a way round a refused resume.
			if task != nil {
				if _, gerr := s.applyTaskControlWithCause(task, "resume", nil); gerr != nil {
					out.GenericError = gerr.Error()
				} else {
					out.GenericError = "ACCEPTED"
				}
			}
		}
		p17eWriteJSON(t, filepath.Join(ctl, fmt.Sprintf("resume-%d-%d.json", pid, attempt)), out)
	}
	switch {
	case cfg.Mode == "start" && providerErr == nil:
		s.engine.Run(ctx, task)
	case cfg.Mode == "recover" && !cfg.NoResume:
		resume()
	}

	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(ctl, "stop")); err == nil {
			cancel()
			api.Close()
			s.releasePlanOwnerships()
			os.Exit(0)
		}
		// The harness changes the task's scope through the panel, as an
		// operator would, to prove a retry does not follow it.
		if raw, err := os.ReadFile(filepath.Join(ctl, "add-scope")); err == nil {
			_ = os.Remove(filepath.Join(ctl, "add-scope"))
			if _, err := m.Assets().AddOperatorScope(state.TaskID, "ip", strings.TrimSpace(string(raw)), "phase17f changed scope"); err != nil {
				t.Errorf("add scope: %v", err)
			}
			_ = os.WriteFile(filepath.Join(ctl, "add-scope-done"), nil, 0o600)
		}
		again := filepath.Join(ctl, fmt.Sprintf("resume-again-%d", attempt+1))
		if _, err := os.Stat(again); err == nil {
			resume()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("panel process was neither killed nor stopped by the harness")
}
