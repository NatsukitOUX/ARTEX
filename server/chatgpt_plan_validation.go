package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/faultpoint"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/artex/server/perm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

// Plan validation mode.
//
// The guarded ChatGPT Plan workflow has no production entry point: no route
// creates a guarded task, no provider registry knows the Plan provider, and
// the task selector does not offer it. Validation mode is the one way to run
// that workflow in the shipped binary, and it is built so that it cannot be
// mistaken for, or turned into, the real thing:
//
//   - It is switched on only by the process environment at start, with an
//     explicit acknowledgement value. No request, setting, database row or UI
//     control can switch it on or change it afterwards.
//   - The model endpoint must be http://127.0.0.1:<port>/v1/responses. That is
//     enforced here and again by chatgptplan.NewCompatibilityProvider, which
//     accepts nothing else. The provider admits only fixture_* tool names.
//   - The OAuth client of the process is pointed at a reserved, unresolvable
//     issuer (planValidationIssuer). A real ChatGPT credential is therefore
//     refused, a synthetic one can never be refreshed against OpenAI, and the
//     ordinary Plan OAuth login does not work in this mode.
//   - Guarded tasks are created only by the validation route, by an
//     authenticated user who gives consent, with a synthetic credential that
//     authenticates nowhere, and the sandbox must be in required mode.
//   - The ordinary task routes and the task selector are untouched.
//
// Independently of the mode, a guarded task is never given the agents of the
// ordinary provider chain (see planAgentsFor).

const (
	// PlanValidationAck is the value ARTEX_PLAN_VALIDATION must have.
	PlanValidationAck = "synthetic-fixtures-only"

	planValidationIssuer = "https://plan-validation.invalid"
	planValidationModel  = "fixture-model"
)

// PlanValidationConfig is the validated start-up configuration of the mode.
type PlanValidationConfig struct {
	// MockResponsesURL is the loopback mock Responses endpoint.
	MockResponsesURL string
	// Faultpoint, when set, names a faultpoint at which the process blocks for
	// good after writing a marker file, so a harness can kill it exactly there.
	// FaultpointDetail narrows it to one subject (a tool name).
	Faultpoint       string
	FaultpointDetail string
	// Observe writes a marker file for each faultpoint the process passes,
	// without blocking anywhere. It is implied by Faultpoint.
	Observe bool
	// ArtexTools gives validation tasks ARTEX's own tools, filtered by the
	// guarded admission table, instead of the fixture set.
	ArtexTools bool
}

// PlanValidationFromEnv reads the mode from the process environment. It returns
// nil when the mode is off, and an error for anything half-configured: a
// validation variable without the acknowledgement must stop the start, not be
// ignored.
func PlanValidationFromEnv(getenv func(string) string, sandboxMode string) (*PlanValidationConfig, error) {
	ack := getenv("ARTEX_PLAN_VALIDATION")
	mock := getenv("ARTEX_PLAN_VALIDATION_MOCK_URL")
	fault := getenv("ARTEX_PLAN_VALIDATION_FAULTPOINT")
	tools := getenv("ARTEX_PLAN_VALIDATION_TOOLS")
	if ack == "" {
		if mock != "" || fault != "" || tools != "" {
			return nil, errors.New("ARTEX_PLAN_VALIDATION_MOCK_URL/_FAULTPOINT/_TOOLS are set without ARTEX_PLAN_VALIDATION")
		}
		return nil, nil
	}
	if ack != PlanValidationAck {
		return nil, fmt.Errorf("ARTEX_PLAN_VALIDATION must be %q or unset", PlanValidationAck)
	}
	if sandboxMode != sandbox.ModeRequired {
		return nil, errors.New("plan validation mode requires ARTEX_SANDBOX=required")
	}
	if err := chatgptplan.CheckLoopbackMockURL(mock); err != nil {
		return nil, fmt.Errorf("ARTEX_PLAN_VALIDATION_MOCK_URL: %w", err)
	}
	cfg := &PlanValidationConfig{MockResponsesURL: mock}
	switch tools {
	case "", "fixture":
	case "artex":
		cfg.ArtexTools = true
	default:
		return nil, errors.New("ARTEX_PLAN_VALIDATION_TOOLS must be \"fixture\" or \"artex\"")
	}
	if fault == "observe" {
		cfg.Observe = true
	} else if fault != "" {
		cfg.Observe = true
		cfg.Faultpoint, cfg.FaultpointDetail, _ = strings.Cut(fault, "|")
		if !faultpoint.Known(cfg.Faultpoint) {
			return nil, fmt.Errorf("ARTEX_PLAN_VALIDATION_FAULTPOINT: unknown faultpoint %q", cfg.Faultpoint)
		}
	}
	return cfg, nil
}

// WithPlanValidation switches plan validation mode on for this process.
func WithPlanValidation(cfg *PlanValidationConfig) Option {
	return func(s *Server) { s.planValidation = cfg }
}

// planValidationAgents are the agents of one guarded validation task.
type planValidationAgents struct {
	pl *agent.Planner
	wk *agent.Worker
}

type planValidationState struct {
	mu     sync.Mutex
	agents map[string]*planValidationAgents
	// guarded caches which tasks are guarded: true for good, false briefly.
	guarded map[string]planGuardedEntry
}

type planGuardedEntry struct {
	guarded bool
	until   time.Time
}

// planAgentsFor is consulted before the ordinary provider chain. guarded is
// true for every guarded Plan task, whether or not this process can run it;
// such a task gets the guarded agents or none, never the ordinary ones.
func (s *Server) planAgentsFor(t *Task) (pl *agent.Planner, wk *agent.Worker, guarded bool) {
	if t == nil || s.m == nil || s.m.pg == nil {
		return nil, nil, false
	}
	now := time.Now()
	st := &s.planValidationRT
	st.mu.Lock()
	if a := st.agents[t.ID]; a != nil {
		st.mu.Unlock()
		return a.pl, a.wk, true
	}
	if e, ok := st.guarded[t.ID]; ok && (e.guarded || now.Before(e.until)) {
		st.mu.Unlock()
		return nil, nil, e.guarded
	}
	st.mu.Unlock()
	tid, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	isGuarded, err := s.m.pg.IsChatGPTPlanTask(ctx, tid)
	if err != nil {
		// Unknown is treated as guarded for this call and not cached.
		return nil, nil, true
	}
	st.mu.Lock()
	if st.guarded == nil {
		st.guarded = map[string]planGuardedEntry{}
	}
	st.guarded[t.ID] = planGuardedEntry{guarded: isGuarded, until: now.Add(2 * time.Second)}
	st.mu.Unlock()
	return nil, nil, isGuarded
}

func (s *Server) planValidationTask(taskID int64) bool {
	st := &s.planValidationRT
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.agents[strconv.FormatInt(taskID, 10)] != nil
}

func (s *Server) planValidationActive() bool {
	st := &s.planValidationRT
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.agents) > 0
}

// initPlanValidation applies the mode to a new server. Called once from New.
func (s *Server) initPlanValidation() {
	cfg := s.planValidation
	if cfg == nil {
		return
	}
	slog.Warn("[plan-validation] PLAN VALIDATION MODE IS ON: guarded ChatGPT Plan tasks can be created through /api/chatgpt-plan/validation and run against the loopback mock model with fixture tools only. Plan OAuth is disabled. Do not use this process for real work.",
		"mock", cfg.MockResponsesURL, "faultpoint", cfg.Faultpoint)
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: planValidationIssuer}}
	s.planReplaySafeExtra = map[string]bool{"fixture_http_get": true, "fixture_traffic_search": true}
	if cfg.ArtexTools {
		s.planAdmitTool = planToolAdmitted
	}
	// WebFetch is added to a run after the tool resolver and sends from the
	// panel, not the sandbox; no guarded task is given it, whichever tool set
	// it runs with.
	agent.SetWebFetchWithheld(func(ctx context.Context) bool {
		return s.planValidationTask(agent.RunInfoFrom(ctx).TaskID)
	})
	previous := agent.ToolResolve()
	agent.SetToolResolve(func(ctx context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
		if s.planValidationTask(agent.RunInfoFrom(ctx).TaskID) {
			if !cfg.ArtexTools {
				return planValidationTools(role, base)
			}
			// ARTEX's own tools: the ordinary per-agent bindings first, then
			// the guarded admission table. The table only removes.
			if previous != nil {
				base = previous(ctx, role, base)
			}
			return planGuardedToolSet(role, base)
		}
		if previous != nil {
			return previous(ctx, role, base)
		}
		return base
	})
	if cfg.Observe {
		dir := filepath.Join(s.m.dir, "ctl")
		_ = os.MkdirAll(dir, 0o700)
		pid := os.Getpid()
		var once sync.Once
		var seen sync.Map
		faultpoint.Install(func(name, detail string) {
			if _, dup := seen.LoadOrStore(name+"|"+detail, true); !dup {
				_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("seen-%d-%s-%s", pid, name, detail)), nil, 0o600)
			}
			if cfg.Faultpoint == "" || name != cfg.Faultpoint || (cfg.FaultpointDetail != "" && detail != cfg.FaultpointDetail) {
				return
			}
			once.Do(func() {
				_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("barrier-%d", pid)), []byte(name+" "+detail), 0o600)
				log.Printf("[plan-validation] blocked at faultpoint %s %s", name, detail)
			})
			select {} // held until the process is killed
		})
	}
}

func (s *Server) registerPlanValidationRoutes(mux *apiMux) {
	if s.planValidation == nil {
		return
	}
	s.handle(mux, "POST /api/chatgpt-plan/validation/tasks", perm.Authenticated, s.planValidationCreate)
	s.handle(mux, "POST /api/chatgpt-plan/validation/tasks/{id}/start", perm.Authenticated, s.planValidationStart)
}

// planValidationTools is the tool set of a validation task: ARTEX's own
// planner and worker tools under the fixture names the provider admits, plus
// one fixture that performs a single HTTP GET inside the task sandbox.
func planValidationTools(role string, base []actool.CoreTool) []actool.CoreTool {
	allow := map[string]bool{"planner:add_intent": true, "planner:prove_goal": true, "worker:traffic_search": true, "worker:report_finding": true}
	out := make([]actool.CoreTool, 0, len(base)+1)
	for _, tool := range base {
		if !allow[role+":"+tool.Name()] {
			continue
		}
		if tool.Name() == "add_intent" {
			out = append(out, tool)
			continue
		}
		original := tool
		out = append(out, actool.Build(actool.Spec{Name: "fixture_" + tool.Name(), Schema: tool.InputSchema(), Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			return original.Call(ctx, in, tc)
		}}))
	}
	if role == "worker" {
		out = append(out, actool.Build(actool.Spec{Name: "fixture_http_get",
			Schema: map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []string{"url"}},
			Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
				var args struct {
					URL string `json:"url"`
				}
				if err := json.Unmarshal(in, &args); err != nil {
					return actool.Errorf("fixture_http_get: invalid arguments"), nil
				}
				target, err := planValidationTarget(args.URL)
				if err != nil {
					return actool.Errorf("fixture_http_get: " + err.Error()), nil
				}
				if tc != nil {
					ctx = agent.WithSandboxToolUse(ctx, tc.ToolUseID)
				}
				resp, err := agent.ExecInSandbox(ctx, []string{"curl", "-fsS", "--max-time", "60", target}, "", 70000, nil)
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
}

// planValidationTarget accepts a plain http URL on a literal IP address. The
// sandbox's scope decides whether the address may be reached at all.
func planValidationTarget(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" || len(raw) > 512 || strings.HasPrefix(raw, "-") {
		return "", errors.New("the target must be a plain http URL")
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return "", errors.New("the target host must be a literal IP address")
	}
	if !planValidationAddress(ip) {
		return "", errors.New("the target must be a private, link-local, loopback or documentation address")
	}
	return u.String(), nil
}

// planValidationDocNets are the address blocks reserved for documentation.
var planValidationDocNets = []netip.Prefix{
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32"),
}

// planValidationAddress reports whether ip can be a synthetic target: an
// address that is not routed on the public internet. Validation mode never
// takes a public address as a target, whatever the task's scope says.
func planValidationAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return true
	}
	for _, n := range planValidationDocNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// planValidationCreate creates a guarded validation task for the authenticated
// user and leaves it unstarted: task, scope of exactly one synthetic address,
// goal, an approval rule for the HTTP fixture, a synthetic credential and
// profile, and the consent record bound to the task.
func (s *Server) planValidationCreate(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	var body struct {
		Consent  bool   `json:"consent"`
		TargetIP string `json:"target_ip"`
		// MaxModelRequests is the task's model request budget; 0 means the default.
		MaxModelRequests int `json:"max_model_requests"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	ip, err := netip.ParseAddr(body.TargetIP)
	if !body.Consent || err != nil || !planValidationAddress(ip) {
		writeErr(w, 400, "explicit consent and one synthetic target IP address (private, link-local, loopback or documentation range) are required")
		return
	}
	if body.MaxModelRequests < 0 || body.MaxModelRequests > 1000 {
		writeErr(w, 400, "max_model_requests must be between 1 and 1000, or omitted")
		return
	}
	if body.MaxModelRequests == 0 {
		body.MaxModelRequests = db.DefaultChatGPTPlanModelRequests
	}
	ctx := r.Context()
	fail := func(step string, err error) {
		log.Printf("[plan-validation] create failed at %s: %v", step, err)
		writeErr(w, 500, "validation task not created: "+step)
	}
	cred := &db.ChatGPTPlanCredential{OwnerSubject: actor, ClientID: "oaiapp_validation_" + uuid.NewString(), Issuer: planValidationIssuer, Subject: "validation-fixture",
		Scopes: "openid resource.invoke " + chatgptplan.PlanScope, AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(12 * time.Hour)}
	if err := pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		fail("credential", err)
		return
	}
	profile := &db.ChatGPTPlanModelProfile{Name: "plan-validation-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: planValidationModel}
	if err := pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		fail("profile", err)
		return
	}
	// The tool that reaches the target always asks a human first.
	httpTool := "fixture_http_get"
	if s.planValidation.ArtexTools {
		httpTool = "Bash"
	}
	out, step, err := s.createGuardedSyntheticTask(r, actor, planSyntheticTask{
		Title: "Plan validation task", Description: "Prove the synthetic HTTP response",
		Goal: "The isolated HTTP endpoint returns PHASE16_SYNTHETIC_PROOF",
		IP:   ip, ProfileID: profile.ID, HTTPTool: httpTool, MaxModelRequests: body.MaxModelRequests,
	})
	if err != nil {
		fail(step, err)
		return
	}
	log.Printf("[plan-validation] task %v created for %s (run %v, target %s)", out["task_id"], actor, out["run_id"], ip)
	writeJSON(w, 201, out)
}

// planSyntheticTask describes one guarded task against a synthetic target.
type planSyntheticTask struct {
	Title, Description, Goal string
	IP                       netip.Addr
	ProfileID                int64
	// HTTPTool is the tool that reaches the target; it gets an approval rule.
	HTTPTool         string
	MaxModelRequests int
}

// createGuardedSyntheticTask creates a guarded task and leaves it unstarted:
// the task, a scope of exactly one synthetic address, the goal, an approval
// rule for the tool that reaches the target, the consent record bound to the
// task, and its model request budget. The caller has authenticated actor,
// obtained explicit consent and checked that IP is a synthetic address. On
// failure it returns the step that failed.
func (s *Server) createGuardedSyntheticTask(r *http.Request, actor string, spec planSyntheticTask) (map[string]any, string, error) {
	pg, ctx, ip := s.m.pg, r.Context(), spec.IP
	if !planValidationAddress(ip) {
		return nil, "target", errors.New("not a synthetic address")
	}
	if err := s.m.SetTrafficEnabled(true); err != nil {
		return nil, "traffic", err
	}
	if err := pg.SetBool(settingAgentTrafficBinding, true); err != nil {
		return nil, "traffic binding", err
	}
	on := true
	task, err := s.m.CreateTaskWithOptions(spec.Title, spec.Description, db.TaskCreateOptions{TargetGate: &on})
	if err != nil {
		return nil, "task", err
	}
	// Nothing runs the task until a start route does: it has no agents.
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)
	out := map[string]any{"task_id": taskID}
	if _, err := s.m.Assets().AddOperatorScope(taskID, "ip", ip.String(), "guarded Plan synthetic target"); err != nil {
		return nil, "scope", err
	}
	assetID, err := s.m.Assets().UpsertIP(db.UpsertIPReq{IP: ip.String(), TaskID: taskID})
	if err != nil {
		return nil, "asset", err
	}
	goalID, err := task.Store.AddGoal(map[string]any{"text": spec.Goal}, "fixture")
	if err != nil {
		return nil, "goal", err
	}
	httpTool := spec.HTTPTool
	rule := "plan validation HTTP approval (" + httpTool + ")"
	var rules int
	if err := pg.QueryRowContext(ctx, `SELECT count(*) FROM intercept_rules WHERE name=$1`, rule).Scan(&rules); err != nil {
		return nil, "rule", err
	}
	if rules == 0 {
		if _, err := pg.CreateInterceptRule(rule, "tool_name", "string", httpTool, "ask", "approve one isolated GET", 1000, true, false, 0, "deny"); err != nil {
			return nil, "rule", err
		}
	}
	enabled, err := task.interceptor.GetEnabledTools()
	if err != nil {
		return nil, "approval tools", err
	}
	has := false
	for _, name := range enabled {
		has = has || name == httpTool
	}
	if !has {
		if err := task.interceptor.SetEnabledTools(append(enabled, httpTool)); err != nil {
			return nil, "approval tools", err
		}
	}
	runID := uuid.New()
	if err := s.authorizeGuardedLocalRun(r, runID, spec.ProfileID, true); err != nil {
		return nil, "consent", err
	}
	if err := pg.BindChatGPTPlanRunToTask(ctx, runID, taskID, actor, s.pwdVersion.Load()); err != nil {
		return nil, "binding", err
	}
	if err := pg.SetChatGPTPlanModelBudget(ctx, taskID, spec.MaxModelRequests, actor); err != nil {
		return nil, "model budget", err
	}
	out["run_id"], out["asset_id"], out["goal_id"] = runID.String(), assetID, goalID
	return out, "", nil
}

// planValidationStart starts a validation task that has never run. A task that
// any panel process has claimed before is continued only through the operator
// recovery routes.
func (s *Server) planValidationStart(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	taskID, ok := planOperatorTask(w, r)
	if !ok {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	runID, err := pg.ChatGPTPlanTaskOwner(r.Context(), taskID, actor)
	if err != nil {
		writeErr(w, 403, "Forbidden")
		return
	}
	task, found := s.m.Task(strconv.FormatInt(taskID, 10))
	if !found {
		writeErr(w, 403, "Forbidden")
		return
	}
	s.planOwned.decide.Lock()
	defer s.planOwned.decide.Unlock()
	claimed, err := pg.ChatGPTPlanTaskHasClaims(r.Context(), taskID)
	held, herr := pg.ChatGPTPlanTaskHeld(r.Context(), taskID)
	if err != nil || herr != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if claimed || held {
		writeErr(w, 409, "the task has run before; continue it through the recovery routes")
		return
	}
	if err := s.bindPlanValidation(r, runID, taskID); err != nil {
		writeErr(w, 409, "the guarded provider could not be bound: "+err.Error())
		return
	}
	s.engine.Run(s.ctx, task)
	log.Printf("[plan-validation] task %d started by %s", taskID, actor)
	writeJSON(w, 200, map[string]any{"task_id": taskID, "started": true})
}

// bindPlanValidation gives this process the task's guarded provider, on the
// authority of the authenticated owner's request, and installs the task's
// agents. Outside validation mode it does nothing and reports that.
func (s *Server) bindPlanValidation(r *http.Request, runID uuid.UUID, taskID int64) error {
	cfg := s.planValidation
	if cfg == nil {
		return errors.New("this panel has no guarded Plan provider")
	}
	id := strconv.FormatInt(taskID, 10)
	task, ok := s.m.Task(id)
	if !ok {
		return errors.New("task not found")
	}
	provider, err := s.guardedLocalPlanProviderForTaskFixture(r, runID, taskID, cfg.MockResponsesURL, !cfg.ArtexTools)
	if err != nil {
		return err
	}
	tx := transcript.NewStore(filepath.Join(s.m.dir, "transcripts"))
	planner := agent.NewPlanner(provider, planValidationModel, s.m.dir, tx, 100000, 6)
	worker := agent.NewWorker(provider, planValidationModel, s.m.dir, tx, 100000, 6, s.m.HostTools()...)
	planner.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	worker.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	st := &s.planValidationRT
	st.mu.Lock()
	if st.agents == nil {
		st.agents = map[string]*planValidationAgents{}
	}
	st.agents[id] = &planValidationAgents{pl: planner, wk: worker}
	st.mu.Unlock()
	return nil
}
