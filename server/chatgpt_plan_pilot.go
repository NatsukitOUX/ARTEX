package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/artex/server/perm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

// Plan live pilot mode.
//
// This is the only way a model request of an ARTEX task reaches the real
// ChatGPT plan endpoint, and it is built to carry exactly one supervised task:
//
//   - It is off unless the process is started with ARTEX_PLAN_LIVE_PILOT set
//     to the acknowledgement value. No request, setting, database row or UI
//     control switches it on, and it cannot be combined with plan validation
//     mode. The sandbox must be in required mode.
//   - The provider is chatgptplan.ProductionProvider, whose endpoint is the
//     constant https://api.openai.com/v1/responses. Its only credential is the
//     OAuth access token of the account the owner connected; there is no
//     API-key path and no other provider behind it.
//   - One task per process. It is created unstarted for the authenticated
//     owner of a connected account, against one synthetic (non-public) target
//     address, with a model request budget of at most three that cannot be
//     extended, and with two tools: add_intent for the planner and one HTTP
//     GET inside the sandbox for the worker, which a human approves each time.
//     (Both agents also keep the loop's in-memory TodoWrite scratch list.)
//   - Creating the task sends nothing. A model request is sent only after the
//     owner confirms the start with a phrase that names the task.
//   - A model request that fails holds the task. A held pilot task is not
//     resumed or retried; a new pilot needs a new process.
//
// The task selector, the ordinary task routes and the provider registry are
// untouched: the mode adds two routes and nothing else.

const (
	// PlanLivePilotAck is the value ARTEX_PLAN_LIVE_PILOT must have.
	PlanLivePilotAck = "one-supervised-synthetic-task"

	// planPilotMaxModelRequests is the pilot's model request budget. It is a
	// ceiling: a pilot can ask for less, never for more, and never extend it.
	planPilotMaxModelRequests = 3

	planPilotHTTPTool = "fixture_http_get"
)

// PlanLivePilotConfig is the validated start-up configuration of the mode.
type PlanLivePilotConfig struct{}

// PlanLivePilotFromEnv reads the mode from the process environment. It returns
// nil when the mode is off and an error for any value but the acknowledgement,
// for a sandbox that is not required, and for a process that also asks for
// plan validation mode.
func PlanLivePilotFromEnv(getenv func(string) string, sandboxMode string) (*PlanLivePilotConfig, error) {
	ack := getenv("ARTEX_PLAN_LIVE_PILOT")
	if ack == "" {
		return nil, nil
	}
	if ack != PlanLivePilotAck {
		return nil, fmt.Errorf("ARTEX_PLAN_LIVE_PILOT must be %q or unset", PlanLivePilotAck)
	}
	if getenv("ARTEX_PLAN_VALIDATION") != "" {
		return nil, errors.New("ARTEX_PLAN_LIVE_PILOT cannot be combined with ARTEX_PLAN_VALIDATION")
	}
	if sandboxMode != sandbox.ModeRequired {
		return nil, errors.New("plan live pilot mode requires ARTEX_SANDBOX=required")
	}
	return &PlanLivePilotConfig{}, nil
}

// WithPlanLivePilot switches plan live pilot mode on for this process.
func WithPlanLivePilot(cfg *PlanLivePilotConfig) Option {
	return func(s *Server) { s.planPilot = cfg }
}

type planPilotState struct {
	mu      sync.Mutex
	taskID  int64
	started bool
}

// planPilotToolAdmitted is the pilot's whole admission table. TodoWrite is the
// agent loop's own scratch list: it is added to every session after the tool
// resolver, lives in memory for that session and touches nothing else.
func planPilotToolAdmitted(name string) bool {
	return name == "add_intent" || name == planPilotHTTPTool || name == "TodoWrite"
}

// planPilotTools is the tool set of the pilot task: the planner can open an
// intent, the worker can make one kind of request, and that is all.
func planPilotTools(role string, base []actool.CoreTool) []actool.CoreTool {
	all := planValidationTools(role, base)
	out := make([]actool.CoreTool, 0, 1)
	for _, tool := range all {
		if (role == "planner" && tool.Name() == "add_intent") || (role == "worker" && tool.Name() == planPilotHTTPTool) {
			out = append(out, tool)
		}
	}
	return out
}

// planPilotConfirmation is the phrase the owner sends to start the pilot.
func planPilotConfirmation(taskID int64) string {
	return fmt.Sprintf("send live model requests for task %d", taskID)
}

// initPlanLivePilot applies the mode to a new server. Called once from New.
func (s *Server) initPlanLivePilot() {
	if s.planPilot == nil {
		return
	}
	if s.planValidation != nil {
		// PlanLivePilotFromEnv refuses the combination; a caller that built
		// both options anyway gets validation mode only.
		slog.Error("[plan-pilot] plan validation mode is on; live pilot mode is NOT enabled")
		s.planPilot = nil
		return
	}
	slog.Warn("[plan-pilot] PLAN LIVE PILOT MODE IS ON: one supervised guarded task can send model requests to the ChatGPT plan endpoint with the connected account's OAuth token. Nothing is sent until the owner creates the task and confirms its start.",
		"endpoint", chatgptplan.OfficialEndpoints().Responses, "max_model_requests", planPilotMaxModelRequests)
	s.planReplaySafeExtra = map[string]bool{planPilotHTTPTool: true}
	agent.SetWebFetchWithheld(func(ctx context.Context) bool {
		return s.planValidationTask(agent.RunInfoFrom(ctx).TaskID)
	})
	previous := agent.ToolResolve()
	agent.SetToolResolve(func(ctx context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
		if s.planValidationTask(agent.RunInfoFrom(ctx).TaskID) {
			return planPilotTools(role, base)
		}
		if previous != nil {
			return previous(ctx, role, base)
		}
		return base
	})
}

func (s *Server) registerPlanPilotRoutes(mux *apiMux) {
	if s.planPilot == nil {
		return
	}
	s.handle(mux, "POST /api/chatgpt-plan/pilot/tasks", perm.Authenticated, s.planPilotCreate)
	s.handle(mux, "POST /api/chatgpt-plan/pilot/tasks/{id}/start", perm.Authenticated, s.planPilotStart)
}

// planPilotCredential is the check of the account a pilot uses, at creation,
// at start and before every model request: connected through the official
// issuer, complete, granted both plan-usage scopes, and not an API key.
func (s *Server) planPilotCredential(c *db.ChatGPTPlanCredential) error {
	if c == nil {
		return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication}
	}
	if err := s.requirePlanCredential(c); err != nil {
		return err
	}
	// planPilotHTTP is set by tests only, together with a mock issuer.
	if s.planPilotHTTP == nil && c.Issuer != chatgptplan.OfficialEndpoints().Issuer {
		return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication, BodyShape: "not_an_official_account"}
	}
	if chatgptplan.LooksLikeAPIKey(c.AccessToken) || chatgptplan.LooksLikeAPIKey(c.RefreshToken) {
		return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication, BodyShape: "api_key_refused"}
	}
	return nil
}

// planPilotCreate prepares the pilot task and leaves it unstarted. It contacts
// nothing outside this machine.
func (s *Server) planPilotCreate(w http.ResponseWriter, r *http.Request) {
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
		Consent   bool   `json:"consent"`
		ProfileID int64  `json:"profile_id"`
		TargetURL string `json:"target_url"`
		// MaxModelRequests may lower the budget; 0 means the pilot maximum.
		MaxModelRequests int `json:"max_model_requests"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	target, terr := planValidationTarget(body.TargetURL)
	if !body.Consent || body.ProfileID <= 0 || terr != nil {
		writeErr(w, 400, "explicit consent, a ChatGPT plan model profile and one plain http target URL on a synthetic IP address (private, link-local, loopback or documentation range) are required")
		return
	}
	if body.MaxModelRequests < 0 || body.MaxModelRequests > planPilotMaxModelRequests {
		writeErr(w, 400, fmt.Sprintf("max_model_requests must be between 1 and %d, or omitted", planPilotMaxModelRequests))
		return
	}
	if body.MaxModelRequests == 0 {
		body.MaxModelRequests = planPilotMaxModelRequests
	}
	parsed, _ := url.Parse(target)
	ip, _ := netip.ParseAddr(parsed.Hostname())
	ctx := r.Context()
	profile, err := pg.ChatGPTPlanModelProfile(ctx, body.ProfileID)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	var cred *db.ChatGPTPlanCredential
	if profile != nil {
		if cred, err = pg.ChatGPTPlanCredential(ctx, profile.AccountID); err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
	}
	// One answer for a profile that does not exist and one that is not the
	// caller's.
	if profile == nil || cred == nil || cred.OwnerSubject != actor {
		writeErr(w, 403, "Forbidden")
		return
	}
	if err := s.planPilotCredential(cred); err != nil {
		writeErr(w, 409, "the selected ChatGPT account cannot be used for plan requests: reconnect it and grant plan usage")
		return
	}
	st := &s.planPilotRT
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.taskID != 0 {
		writeErr(w, 409, "this panel process has already prepared its one pilot task; restart the panel to prepare another")
		return
	}
	out, step, err := s.createGuardedSyntheticTask(r, actor, planSyntheticTask{
		Title:       "Plan live pilot task",
		Description: "Supervised pilot. Make exactly one HTTP GET request to " + target + " with the " + planPilotHTTPTool + " tool, using that exact URL, then state the response body. Do nothing else.",
		Goal:        "One HTTP GET of " + target + " was made with " + planPilotHTTPTool + " and its response body was stated",
		IP:          ip, ProfileID: profile.ID, HTTPTool: planPilotHTTPTool, MaxModelRequests: body.MaxModelRequests,
	})
	if err != nil {
		log.Printf("[plan-pilot] create failed at %s: %v", step, err)
		writeErr(w, 500, "pilot task not created: "+step)
		return
	}
	taskID, _ := out["task_id"].(int64)
	st.taskID = taskID
	out["model"], out["max_model_requests"] = profile.Model, body.MaxModelRequests
	out["endpoint"] = chatgptplan.OfficialEndpoints().Responses
	out["started"] = false
	out["start_confirmation"] = planPilotConfirmation(taskID)
	log.Printf("[plan-pilot] task %d prepared for %s (run %v, model %s, target %s, budget %d). No model request has been sent.", taskID, actor, out["run_id"], profile.Model, target, body.MaxModelRequests)
	writeJSON(w, 201, out)
}

// planPilotStart starts the prepared pilot task. This is the request that
// allows live model requests, and it must carry the confirmation phrase.
func (s *Server) planPilotStart(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		Confirm string `json:"confirm"`
	}
	if !decodePlanDecision(w, r, &body) {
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
	if body.Confirm != planPilotConfirmation(taskID) {
		writeErr(w, 400, fmt.Sprintf("starting the pilot sends live model requests to OpenAI on the connected ChatGPT plan; confirm with exactly %q", planPilotConfirmation(taskID)))
		return
	}
	st := &s.planPilotRT
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.taskID != taskID {
		writeErr(w, 409, "this task is not the pilot task this panel process prepared")
		return
	}
	if st.started {
		writeErr(w, 409, "the pilot task was already started; a pilot task is started once")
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
		writeErr(w, 409, "the task has run before; a pilot task is started once")
		return
	}
	if err := s.bindPlanPilot(r, runID, taskID); err != nil {
		log.Printf("[plan-pilot] task %d: provider not bound: %v", taskID, err)
		writeErr(w, 409, "the live provider could not be bound: "+planModelErrorReason(err))
		return
	}
	st.started = true
	s.engine.Run(s.ctx, task)
	log.Printf("[plan-pilot] task %d STARTED by %s: live model requests are now possible, at most %d", taskID, actor, planPilotMaxModelRequests)
	writeJSON(w, 200, map[string]any{"task_id": taskID, "started": true})
}

// bindPlanPilot gives this process the pilot task's production provider, on
// the authority of the authenticated owner's confirmed start request, wrapped
// in the task's continuation journal and request budget like every guarded
// provider.
func (s *Server) bindPlanPilot(r *http.Request, runID uuid.UUID, taskID int64) error {
	if s.planPilot == nil {
		return errors.New("this panel has no live Plan provider")
	}
	id := strconv.FormatInt(taskID, 10)
	task, ok := s.m.Task(id)
	if !ok {
		return errors.New("task not found")
	}
	a, actor, token, err := s.planRunTokenSource(r, runID, taskID, s.planPilotCredential)
	if err != nil {
		return err
	}
	cred, err := s.m.pg.ChatGPTPlanCredential(r.Context(), a.AccountID)
	if err != nil {
		return err
	}
	if cred == nil || cred.OwnerSubject != actor {
		return db.ErrChatGPTPlanRunUnauthorized
	}
	if err := s.planPilotCredential(cred); err != nil {
		return err
	}
	// The grant carries the scopes the account was actually granted, as stored
	// from its last token response, not an assumed set.
	base, err := chatgptplan.NewProductionProvider(chatgptplan.ProductionConfig{
		HTTP:      s.planPilotHTTP,
		Grant:     chatgptplan.PrototypeGrant{AccountID: a.AccountID, OwnerSubject: actor, ActorSubject: actor, Consent: true, Scopes: cred.Scopes, Model: a.Model},
		Token:     token,
		ClientID:  cred.ClientID,
		AdmitTool: planPilotToolAdmitted,
	})
	if err != nil {
		return err
	}
	own, err := s.ownGuardedPlanTask(r.Context(), runID, taskID, actor, s.pwdVersion.Load())
	if err != nil {
		return err
	}
	s.planOwned.mu.Lock()
	own.provider = true
	own.cont.HoldOnModelError = true
	own.cont.ModelErrorReason = planModelErrorReason
	s.planOwned.mu.Unlock()
	provider := own.cont.Provider(base)
	tx := transcript.NewStore(filepath.Join(s.m.dir, "transcripts"))
	planner := agent.NewPlanner(provider, a.Model, s.m.dir, tx, 100000, 6)
	worker := agent.NewWorker(provider, a.Model, s.m.dir, tx, 100000, 6, s.m.HostTools()...)
	planner.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	worker.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	vs := &s.planValidationRT
	vs.mu.Lock()
	if vs.agents == nil {
		vs.agents = map[string]*planValidationAgents{}
	}
	vs.agents[id] = &planValidationAgents{pl: planner, wk: worker}
	vs.mu.Unlock()
	return nil
}

// planModelErrorReason describes a failed model request for the hold record
// and the operator. It uses only the classified, bounded fields of the error:
// never upstream body text, model output or a credential.
func planModelErrorReason(err error) string {
	var api *chatgptplan.APIError
	switch {
	case errors.As(err, &api):
		out := "the plan request failed: " + string(api.Kind)
		if api.Status != 0 {
			out += fmt.Sprintf(", HTTP %d", api.Status)
		}
		for _, f := range [][2]string{{"code", api.Code}, {"param", api.Param}, {"shape", api.BodyShape}, {"request", api.RequestID}} {
			if f[1] != "" {
				out += ", " + f[0] + " " + f[1]
			}
		}
		switch api.Kind {
		case chatgptplan.KindQuota:
			out += " (usage limit reached; see https://chatgpt.com/settings/usage; no other billing path is used)"
		case chatgptplan.KindAuthentication:
			out += " (the account must be reconnected if this persists)"
		}
		return out
	case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
		return "consent for the task is revoked or expired, or the login session changed"
	case errors.Is(err, db.ErrChatGPTPlanTaskClaimed):
		return "another panel process owns the task"
	default:
		return "the plan request could not be completed"
	}
}
