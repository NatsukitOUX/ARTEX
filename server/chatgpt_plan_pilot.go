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
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/Autumn-27/artex/server/perm"
	"github.com/Autumn-27/artex/traffic"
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
//     address, with a model request budget of at most five (three unless more is asked for) that cannot be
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

	// planPilotMaxModelRequests is the ceiling of the pilot's model request
	// budget: a pilot can ask for less, never for more, and never extend it.
	// Three requests end at the worker's tool call (planner two, worker one),
	// as the second live run showed; five leave room for the worker to read
	// the tool result.
	planPilotMaxModelRequests = 5
	// planPilotFinishedReason is recorded when the host ends a pilot task. The
	// status becomes done because the bounded workflow ran to its end; it says
	// nothing about a security objective, and the goal stays open.
	planPilotFinishedReason = "Host records: the approved GET ran once, its intent is done and the planner added no work. No goal was proven and no finding was made; the goal stays open."
	// planPilotDefaultModelRequests is the budget when none is asked for.
	planPilotDefaultModelRequests = 3

	planPilotHTTPTool = "fixture_http_get"
)

// PlanLivePilotConfig is the validated start-up configuration of the mode.
type PlanLivePilotConfig struct {
	// TaskRequests is the most model requests one live task may be given
	// (1 to planPilotMaxModelRequests). Zero means planPilotMaxModelRequests.
	TaskRequests int
	// AccountDailyRequests is the most live requests one ChatGPT account may
	// be asked for in a UTC day. Zero means DefaultPlanAccountDailyRequests.
	AccountDailyRequests int
	// SystemDailyRequests is the most live requests this installation records
	// in a UTC day. Zero means DefaultPlanSystemDailyRequests.
	SystemDailyRequests int
	// RaiseDailyLimits makes this panel's daily limits the database's
	// ceiling even where they are higher than the stored one. Without it a
	// panel can only lower the ceiling. It is the operator's deliberate
	// decision and is recorded.
	RaiseDailyLimits bool
	// RaiseFrom binds the raise to the stored limits it was decided
	// against: it happens only while those are still the stored ones. The
	// environment always sets it; only a test leaves it nil.
	RaiseFrom *db.ChatGPTPlanRequestLimits
	// ToolTier is the highest tool tier a task of this process may be
	// prepared or run with (0 to planPilotMaxToolTier). Zero, the default,
	// is the pilot's two tools.
	ToolTier int
}

// parsePlanLimitsRaise reads ARTEX_PLAN_DAILY_LIMITS_RAISE:
//
//	from=<account>/<system>,to=<account>/<system>
//
// "from" is the stored limits the operator is raising, "to" the limits this
// panel is configured with. Naming both makes the raise a decision about one
// known state: it cannot be repeated by a restart with the variable left in
// place, and it does not undo a limit another panel lowered in the meantime.
func parsePlanLimitsRaise(raw string, configured db.ChatGPTPlanRequestLimits) (*db.ChatGPTPlanRequestLimits, error) {
	bad := errors.New(`ARTEX_PLAN_DAILY_LIMITS_RAISE must be "from=<account>/<system>,to=<account>/<system>" or unset: from is the stored daily limits, to is exactly the limits this panel is configured with`)
	var from, to db.ChatGPTPlanRequestLimits
	if n, err := fmt.Sscanf(raw, "from=%d/%d,to=%d/%d", &from.AccountPerDay, &from.SystemPerDay, &to.AccountPerDay, &to.SystemPerDay); err != nil || n != 4 ||
		raw != fmt.Sprintf("from=%d/%d,to=%d/%d", from.AccountPerDay, from.SystemPerDay, to.AccountPerDay, to.SystemPerDay) {
		return nil, bad
	}
	for _, v := range []int{from.AccountPerDay, from.SystemPerDay, to.AccountPerDay, to.SystemPerDay} {
		if v < 1 || v > maxPlanDailyRequests {
			return nil, bad
		}
	}
	if to != configured {
		return nil, fmt.Errorf("ARTEX_PLAN_DAILY_LIMITS_RAISE names to=%d/%d, and this panel is configured with %d/%d (ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS / ARTEX_PLAN_SYSTEM_DAILY_REQUESTS or the defaults)",
			to.AccountPerDay, to.SystemPerDay, configured.AccountPerDay, configured.SystemPerDay)
	}
	return &from, nil
}

// ARTEX's own development limits on live model requests. They are not, and
// do not assume anything about, the limits of a ChatGPT subscription.
const (
	DefaultPlanAccountDailyRequests = 10
	DefaultPlanSystemDailyRequests  = 20
	maxPlanDailyRequests            = 100000
)

func (c *PlanLivePilotConfig) taskRequests() int {
	if c == nil || c.TaskRequests <= 0 || c.TaskRequests > planPilotMaxModelRequests {
		return planPilotMaxModelRequests
	}
	return c.TaskRequests
}

// taskRequestsAt is the budget ceiling of a task of the given tier. A limit
// the operator set for the process (ARTEX_PLAN_TASK_REQUESTS) binds every
// tier; without one the tier's own ceiling applies.
func (c *PlanLivePilotConfig) taskRequestsAt(tier int) int {
	if tier <= 0 || tier > planPilotMaxToolTier || (c != nil && c.TaskRequests > 0) {
		return c.taskRequests()
	}
	return planPilotTierRequests[tier]
}

// toolTier is the highest tier this process accepts.
func (c *PlanLivePilotConfig) toolTier() int {
	if c == nil || c.ToolTier < 0 || c.ToolTier > planPilotMaxToolTier {
		return 0
	}
	return c.ToolTier
}

// requestLimits are the daily limits every live request is counted against.
func (c *PlanLivePilotConfig) requestLimits() db.ChatGPTPlanRequestLimits {
	l := db.ChatGPTPlanRequestLimits{AccountPerDay: DefaultPlanAccountDailyRequests, SystemPerDay: DefaultPlanSystemDailyRequests}
	if c != nil && c.AccountDailyRequests > 0 {
		l.AccountPerDay = c.AccountDailyRequests
	}
	if c != nil && c.SystemDailyRequests > 0 {
		l.SystemPerDay = c.SystemDailyRequests
	}
	return l
}

// planLimitFromEnv reads one limit: unset means the default (0 here), and
// anything but a whole number from 1 to max is an error. A limit cannot be
// switched off from the environment.
func planLimitFromEnv(getenv func(string) string, name string, max int) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("%s must be a whole number from 1 to %d, or unset", name, max)
	}
	return n, nil
}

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
	cfg := &PlanLivePilotConfig{}
	var err error
	if cfg.TaskRequests, err = planLimitFromEnv(getenv, "ARTEX_PLAN_TASK_REQUESTS", planPilotMaxModelRequests); err != nil {
		return nil, err
	}
	if cfg.AccountDailyRequests, err = planLimitFromEnv(getenv, "ARTEX_PLAN_ACCOUNT_DAILY_REQUESTS", maxPlanDailyRequests); err != nil {
		return nil, err
	}
	if cfg.SystemDailyRequests, err = planLimitFromEnv(getenv, "ARTEX_PLAN_SYSTEM_DAILY_REQUESTS", maxPlanDailyRequests); err != nil {
		return nil, err
	}
	// The tool tier: unset is tier 0. Not planLimitFromEnv, which has no zero.
	if raw := strings.TrimSpace(getenv("ARTEX_PLAN_PILOT_TOOL_TIER")); raw != "" {
		tier, err := strconv.Atoi(raw)
		if err != nil || tier < 0 || tier > planPilotMaxToolTier || raw != strconv.Itoa(tier) {
			return nil, fmt.Errorf("ARTEX_PLAN_PILOT_TOOL_TIER must be a whole number from 0 to %d, or unset", planPilotMaxToolTier)
		}
		// A process configured from its environment is a real panel: its
		// model requests go to the live endpoint. It gets the tiers that
		// are released for live use and no other.
		if tier > planPilotLiveMaxToolTier {
			return nil, fmt.Errorf("ARTEX_PLAN_PILOT_TOOL_TIER=%d is refused: tool tier %d is validated offline only (mock transport) and is not released for a panel that sends live model requests; the highest live tier is %d", tier, tier, planPilotLiveMaxToolTier)
		}
		cfg.ToolTier = tier
	}
	if raise := getenv("ARTEX_PLAN_DAILY_LIMITS_RAISE"); raise != "" {
		from, err := parsePlanLimitsRaise(raise, cfg.requestLimits())
		if err != nil {
			return nil, err
		}
		cfg.RaiseDailyLimits, cfg.RaiseFrom = true, from
	}
	return cfg, nil
}

// WithPlanLivePilot switches plan live pilot mode on for this process.
func WithPlanLivePilot(cfg *PlanLivePilotConfig) Option {
	return func(s *Server) { s.planPilot = cfg }
}

// planPilotState serializes the pilot's prepare, start and resume decisions
// in this process. What is allowed is decided from the database, so it holds
// across a restart: see planPilotAccountBusy.
type planPilotState struct {
	mu sync.Mutex
	// prepared holds, per task this process prepared and has not started,
	// the mark that tells other panel processes the preparer is still alive.
	prepared map[int64]*db.ChatGPTPlanPilotPreparation
}

// planPilotAccountBusy reports why an account cannot take another live task
// now, or "" when it can. One live task per account can be in flight: a
// second one would share the account's requests and quota with the first.
// With prepared set, a task that is prepared and still startable counts too,
// so that tasks are not prepared in a pile. A held or finished task does not
// count: it sends nothing until an operator decides.
func (s *Server) planPilotAccountBusy(ctx context.Context, accountID, except int64, prepared bool) (string, error) {
	inFlight, err := s.m.pg.ChatGPTPlanPilotTasksInFlight(ctx, accountID, except)
	if err != nil {
		return "", err
	}
	if len(inFlight) > 0 {
		return fmt.Sprintf("live task %d of this ChatGPT account is still in flight; one live task per account runs at a time", inFlight[0]), nil
	}
	if prepared {
		waiting, err := s.m.pg.ChatGPTPlanPilotTasksPrepared(ctx, accountID, except)
		if err != nil {
			return "", err
		}
		if len(waiting) > 0 {
			return fmt.Sprintf("live task %d of this ChatGPT account is prepared and not started; start it or let its consent expire first", waiting[0]), nil
		}
	}
	return "", nil
}

// planPilotToolAdmitted is the admission table of a tier-0 pilot task, the
// pilot's whole table until Phase 20D. TodoWrite is the agent loop's own
// scratch list: it is added to every session after the tool resolver, lives
// in memory for that session and touches nothing else.
func planPilotToolAdmitted(name string) bool {
	return planPilotTierAdmits(0, name)
}

// planPilotOffline reports whether this process's model requests can only
// reach a test transport. planPilotHTTP is an unexported field that nothing
// but a test of this package can set; a panel built by cmd/artex has none,
// and its production provider then uses the live endpoint.
func (s *Server) planPilotOffline() bool { return s.planPilotHTTP != nil }

// planPilotTierUsable reports whether this process may prepare or run a task
// of the tier: within the process's own tier, and above the live ceiling
// only when the process is offline.
func (s *Server) planPilotTierUsable(tier int) bool {
	if s.planPilot == nil || tier < 0 || tier > s.planPilot.toolTier() {
		return false
	}
	return tier <= planPilotLiveMaxToolTier || s.planPilotOffline()
}

// planPilotTaskTier is the stored tool tier of a pilot task, as far as this
// process may run it. A record that cannot be read, a task that is not a
// pilot, or a stored tier above the process's own gives 0: on any doubt the
// task is offered the pilot's two tools and nothing more.
func (s *Server) planPilotTaskTier(ctx context.Context, taskID int64) int {
	if s.planPilot == nil || s.m == nil || s.m.pg == nil {
		return 0
	}
	pilot, err := s.m.pg.ChatGPTPlanPilotTaskOf(ctx, taskID)
	if err != nil || pilot == nil || !s.planPilotTierUsable(pilot.ToolTier) {
		return 0
	}
	return pilot.ToolTier
}

// planPilotTools is the tool set of a pilot task. At tier 0 the planner can
// open an intent, the worker can ask for the one GET, and that is all. A
// higher tier adds the read tools of planPilotTierTools, taken from the
// agent's own tools; the two traffic tools are confined to the exchanges of
// the task's own executions.
func (s *Server) planPilotTools(ctx context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
	tier := s.planPilotTaskTier(ctx, agent.RunInfoFrom(ctx).TaskID)
	out := make([]actool.CoreTool, 0, 1)
	seen := map[string]bool{}
	for _, tool := range base {
		name := tool.Name()
		if name == planPilotHTTPTool || seen[name] || !planPilotTierOffers(tier, role, name) {
			continue
		}
		seen[name] = true
		switch name {
		case "traffic_search":
			var within planPilotSearchWithin
			if tr := s.m.Traffic(); tr != nil {
				within = tr.SearchWithin
			}
			tool = planPilotTrafficSearch(tool, s.planPilotOwnExchanges, within, s.planPilotNoTrafficNote)
		case "traffic_get":
			tool = planPilotScreened(planPilotTrafficGet(tool, s.planPilotOwnExchanges), planPilotReadLimit)
		case "add_intent":
			// The pilot's own tier-0 tool: unchanged.
		default:
			// Every other read: screened for credentials and cut.
			tool = planPilotScreened(tool, planPilotReadLimit)
		}
		out = append(out, tool)
	}
	if role == "worker" {
		out = append(out, s.planPilotHTTPGet())
	}
	return out
}

// planPilotOwnExchanges returns the exchanges the runner bound to executions
// of the calling task.
func (s *Server) planPilotOwnExchanges(ctx context.Context) (map[string]bool, error) {
	taskID := agent.RunInfoFrom(ctx).TaskID
	if taskID <= 0 {
		return nil, errors.New("no task")
	}
	return s.m.pg.ChatGPTPlanTaskCapturedExchanges(ctx, taskID)
}

// The traffic store is the panel's, not a task's: traffic_search and
// traffic_get would return any task's captured exchanges. A pilot task gets
// them only through these two wrappers, which keep the name and the schema.
//
// traffic_search does not call the store's tool at all. It asks the store to
// search within the exchanges the runner bound to the task's own executions
// (traffic.SearchWithin): the restriction is part of the query, before
// ordering and paging, so neither the rows returned nor the page they are on
// depend on any other task's traffic. Filtering the tool's answer afterwards
// would return nothing foreign either, but would let a caller count foreign
// matches by where its own exchange lands, and would hide the task's own
// exchange behind newer foreign ones.
//
// traffic_get passes on an id only when it is one of the task's.
//
// On any doubt (the binding cannot be read, the search fails) the answer is
// an error with no traffic in it.
const planPilotNoTraffic = "No matching traffic of this task."

// planPilotSearchWithin is traffic.(*Traffic).SearchWithin.
type planPilotSearchWithin func(ids []string, host, contains, bodyContains string, page, limit int) ([]traffic.ExchangeMeta, error)

// planPilotNoTrafficNote says why a pilot task has no captured exchange, from
// the host's records: the request has not run, or it ran and nothing was
// captured for it. The second is a capture fault and is reported as one, so
// that an empty answer is not read as "the request left no trace".
func (s *Server) planPilotNoTrafficNote(ctx context.Context) string {
	state, err := s.m.pg.ChatGPTPlanPilotCapture(ctx, agent.RunInfoFrom(ctx).TaskID)
	if err != nil {
		return planPilotNoTraffic
	}
	return planPilotCaptureNote(state)
}

const (
	planPilotNoTrafficYet   = "No traffic of this task yet: its approved request has not completed."
	planPilotNoTrafficFault = "CAPTURE FAULT: this task's approved request ran, and no exchange was captured for it. That is a failure of evidence capture, not a sign that nothing was sent or received. There is no traffic to read."
)

func planPilotCaptureNote(state db.ChatGPTPlanPilotCaptureState) string {
	switch {
	case state.Exchanges > 0:
		return planPilotNoTraffic
	case state.Executed:
		return planPilotNoTrafficFault
	default:
		return planPilotNoTrafficYet
	}
}

func planPilotTrafficSearch(inner actool.CoreTool, ownExchanges func(context.Context) (map[string]bool, error), within planPilotSearchWithin, noTraffic func(context.Context) string) actool.CoreTool {
	return actool.Build(actool.Spec{Name: inner.Name(), Description: "Search the HTTP traffic captured from this task's own approved sandbox request (host is required). Returns an index only: id, method, url, status, resp_len. Use traffic_get(id) for one exchange.",
		Schema: inner.InputSchema(), ReadOnly: func(json.RawMessage) bool { return true },
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			// The arguments of the store's own tool, read the same way.
			var a struct {
				Host, Contains string
				BodyContains   string `json:"body_contains"`
				Limit          int
				Page           int
			}
			_ = json.Unmarshal(in, &a)
			if strings.TrimSpace(a.Host) == "" {
				return actool.Errorf("traffic_search: host is a required parameter (a bare host, host:port, or URL). Nothing is returned"), nil
			}
			own, err := ownExchanges(ctx)
			if err != nil || within == nil {
				return actool.Errorf("traffic_search: the task's captured exchanges could not be read; nothing is returned"), nil
			}
			if len(own) == 0 {
				if noTraffic != nil {
					return actool.Text(noTraffic(ctx)), nil
				}
				return actool.Text(planPilotNoTraffic), nil
			}
			ids := make([]string, 0, len(own))
			for id := range own {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			rows, err := within(ids, a.Host, a.Contains, a.BodyContains, a.Page, a.Limit)
			if err != nil {
				// The store's errors are about the arguments (an unparsable
				// host, a body term that is too short) or its own state;
				// none of their text is passed on.
				return actool.Errorf("traffic_search: the search was refused; host must be a bare host, host:port or URL, and body_contains at least 3 characters. Nothing is returned"), nil
			}
			type liteRow struct {
				ID      string `json:"id"`
				Method  string `json:"method"`
				URL     string `json:"url"`
				Status  int    `json:"status"`
				RespLen int    `json:"resp_len"`
			}
			kept := make([]liteRow, 0, len(rows))
			for _, r := range rows {
				// The store was asked for these ids only; checked again.
				if own[r.ID] {
					// The id is ARTEX's own and is needed for traffic_get;
					// the URL is the target's and is screened.
					url, _ := planRedactSecrets(r.URL)
					kept = append(kept, liteRow{ID: r.ID, Method: r.Method, URL: url, Status: r.Status, RespLen: r.RespLen})
				}
			}
			if len(kept) == 0 {
				return actool.Text(planPilotNoTraffic), nil
			}
			b, _ := json.Marshal(kept)
			return actool.Text(string(b)), nil
		}})
}

func planPilotTrafficGet(inner actool.CoreTool, ownExchanges func(context.Context) (map[string]bool, error)) actool.CoreTool {
	return actool.Build(actool.Spec{Name: inner.Name(), Description: "Fetch the raw request and response of one exchange of this task by the id traffic_search returned (truncated when large).",
		Schema: inner.InputSchema(), ReadOnly: func(json.RawMessage) bool { return true },
		Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var args struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(in, &args) != nil || args.ID == "" {
				return actool.Errorf("traffic_get: id is required"), nil
			}
			own, err := ownExchanges(ctx)
			if err != nil || !own[args.ID] {
				// One answer for an exchange that does not exist and one that
				// is another task's.
				return actool.Errorf("traffic_get: no exchange of this task has that id"), nil
			}
			// The id is passed on alone: no other argument reaches the store.
			exact, _ := json.Marshal(map[string]string{"id": args.ID})
			return inner.Call(ctx, exact, tc)
		}})
}

// planPilotArgv is the one command a pilot task may run in its sandbox: a
// single GET of the approved URL. curl is told not to expand the URL into
// several (globbing), not to follow a redirect and not to retry, so one
// execution is one request.
//
// -q must stay the first argument: it is the only position in which curl
// honours it, and without it curl reads $CURL_HOME, $XDG_CONFIG_HOME or
// $HOME/.curlrc before the command line. The worker's home is writable, and a
// file there can add URLs, change the method, add a body or headers, or
// follow redirects.
func planPilotArgv(target string) []string {
	return []string{"curl", "-q", "-fsS", "--globoff", "--max-redirs", "0", "--retry", "0", "--max-time", "60", "--", target}
}

// planPilotHTTPGet is the worker's tool. Its argument must be the approved
// URL, character for character; the command is built from the stored URL, not
// from the argument. Whether the GET may run at all is not decided here but at
// the sandbox dispatch (admitPlanPilotDispatch), which every call passes.
func (s *Server) planPilotHTTPGet() actool.CoreTool {
	return actool.Build(actool.Spec{Name: planPilotHTTPTool,
		Schema: map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []string{"url"}},
		Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var args struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return actool.Errorf(planPilotHTTPTool + ": invalid arguments"), nil
			}
			pilot, err := s.m.pg.ChatGPTPlanPilotTaskOf(ctx, agent.RunInfoFrom(ctx).TaskID)
			if err != nil || pilot == nil {
				return actool.Errorf(planPilotHTTPTool + ": this task has no approved pilot target; nothing was requested"), nil
			}
			if args.URL != pilot.TargetURL {
				return actool.Errorf(planPilotHTTPTool + ": only the approved target may be requested, exactly as approved: " + pilot.TargetURL + ". Nothing was requested."), nil
			}
			if tc != nil {
				ctx = agent.WithSandboxToolUse(ctx, tc.ToolUseID)
			}
			resp, err := agent.ExecInSandbox(ctx, planPilotArgv(pilot.TargetURL), "", 70000, nil)
			if errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) || errors.Is(err, errPlanPilotRequest) {
				return actool.Errorf(planPilotHTTPTool + ": refused, nothing was requested: " + err.Error()), nil
			}
			if err != nil {
				return actool.Result{}, err
			}
			// The request ran. Whether it was captured is the host's to know
			// and to say: a run without a captured exchange has no evidence
			// behind it, whatever the body was.
			s.planPilotReportCapture(ctx, pilot.TaskID)
			if resp.ExitCode != 0 {
				stderr, _ := planRedactSecrets(resp.Stderr)
				return actool.Errorf(fmt.Sprintf("curl exited %d: %s", resp.ExitCode, stderr)), nil
			}
			// The body goes to the model, and so to the model provider:
			// what looks like a credential in it is replaced first.
			body, replaced := planRedactSecrets(resp.Stdout)
			if replaced > 0 {
				slog.Warn("[plan-pilot] credential-shaped values were removed from the response body before it was given to the model", "task", pilot.TaskID, "replaced", replaced)
			}
			return actool.Text(body), nil
		}})
}

// planPilotReportCapture logs, once the approved request has run, whether an
// exchange was captured for the task. A missing capture is an error of the
// installation and is logged as one; the recovery view shows the same state
// from the database at any later time.
func (s *Server) planPilotReportCapture(ctx context.Context, taskID int64) {
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	own, err := s.m.pg.ChatGPTPlanTaskCapturedExchanges(check, taskID)
	switch {
	case err != nil:
		slog.Error("[plan-pilot] the capture of the approved request could not be checked", "task", taskID, "err", err)
	case len(own) == 0:
		slog.Error("[plan-pilot] CAPTURE FAULT: the approved request ran and no exchange was captured for the task. The run has no captured evidence.", "task", taskID)
	}
}

// errPlanPilotRequest is a pilot dispatch that is not the approved request.
var errPlanPilotRequest = errors.New("the sandbox request is not the pilot's approved GET")

// checkPlanPilotRequest accepts exactly one sandbox request for a pilot task:
// the fixed command with the approved URL, no environment, and an egress scope
// of the approved address alone. The stored target is checked again too, so a
// record that somehow named a public address would admit nothing.
func checkPlanPilotRequest(p *db.ChatGPTPlanPilotTask, req sandbox.ExecRequest) error {
	refuse := func(why string) error { return fmt.Errorf("%w: %s", errPlanPilotRequest, why) }
	canonical, err := planValidationTarget(p.TargetURL)
	if err != nil || canonical != p.TargetURL {
		return refuse("the stored target is not a plain http URL on a synthetic address")
	}
	u, _ := url.Parse(p.TargetURL)
	host, err := netip.ParseAddr(u.Hostname())
	if err != nil || host.Unmap() != p.TargetIP.Unmap() {
		return refuse("the stored target URL and address disagree")
	}
	if !slices.Equal(req.Argv, planPilotArgv(p.TargetURL)) {
		return refuse("the command is not the single GET of the approved URL")
	}
	if len(req.Env) != 0 {
		return refuse("the request carries an environment")
	}
	if len(req.ScopeDomains) != 0 || len(req.ScopeCIDRs) != 1 {
		return refuse("the egress scope is not the approved address alone")
	}
	prefix, err := netip.ParsePrefix(req.ScopeCIDRs[0])
	if err != nil {
		if addr, aerr := netip.ParseAddr(req.ScopeCIDRs[0]); aerr == nil {
			prefix, err = netip.PrefixFrom(addr, addr.BitLen()), nil
		}
	}
	if err != nil || prefix.Addr().Unmap() != host.Unmap() || prefix.Bits() != prefix.Addr().BitLen() {
		return refuse("the egress scope is not the approved address alone")
	}
	return nil
}

// admitPlanPilotDispatch is the pilot's gate at the sandbox dispatch boundary.
// It is reached by every dispatch of a pilot task, in any panel process and
// mode, after the tool call was journaled and before the runner is asked for
// anything. The request must be the approved one, and the dispatch must take
// the task's single GET claim. The claim is a conditional update in the
// database: of any number of calls, approvals, workers or processes, one takes
// it. It is not given back if the execution is then interrupted or fails, so
// the limit is "at most one", never "one that succeeded".
//
// The only dispatch admitted without taking the claim is the same journaled
// call entering again after a restart with the claim already its own; whether
// that execution may start is then decided by the runner's receipt, as for any
// resumed guarded action.
func admitPlanPilotDispatch(ctx context.Context, pg *db.DB, p *db.ChatGPTPlanPilotTask, run agent.RunInfo, req sandbox.ExecRequest, digest string, call *agent.ContinuationCall) error {
	if err := checkPlanPilotRequest(p, req); err != nil {
		return err
	}
	toolUse := agent.SandboxToolUseFrom(ctx)
	if call == nil || toolUse == "" || toolUse != call.ToolUseID || call.IntentID != run.IntentID {
		return fmt.Errorf("%w: the dispatch does not belong to one journaled tool call", errPlanPilotRequest)
	}
	if call.Resumed && p.Claimed && p.IntentID == run.IntentID && p.ToolUseID == toolUse && p.RequestDigest == digest {
		return nil
	}
	return pg.ClaimChatGPTPlanPilotGET(ctx, p.TaskID, run.IntentID, toolUse, digest)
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
	// A pilot task's evidence is the traffic its sandbox request leaves in
	// the scoped capture. Without the capture ingest a task would run and
	// leave none, and nothing would say so.
	if !s.scopedIngest {
		slog.Error("[plan-pilot] the scoped capture ingest is not available (see the [traffic] line above, or traffic capture is not configured); a pilot task's request would not be captured. Live pilot mode is NOT enabled")
		s.planPilot = nil
		return
	}
	// The daily limits are the database's, not this process's: declare this
	// panel's numbers, and be bound by the lowest any panel has declared.
	configured := s.planPilot.requestLimits()
	if s.m == nil || s.m.pg == nil {
		slog.Error("[plan-pilot] no database to record the daily limits in; live pilot mode is NOT enabled")
		s.planPilot = nil
		return
	}
	ceiling, err := s.m.pg.DeclareChatGPTPlanLimitsFrom(s.ctx, configured, uuid.New(), s.planPilot.RaiseDailyLimits, s.planPilot.RaiseFrom)
	if errors.Is(err, db.ErrChatGPTPlanCeilingRaiseStale) {
		// Not raised. The panel runs under the stored limits.
		slog.Error("[plan-pilot] ARTEX_PLAN_DAILY_LIMITS_RAISE was NOT applied: the stored daily limits are not the ones it names as \"from\". Read the current limits and decide again.",
			"named_from_account", s.planPilot.RaiseFrom.AccountPerDay, "named_from_system", s.planPilot.RaiseFrom.SystemPerDay, "stored_account", ceiling.AccountPerDay, "stored_system", ceiling.SystemPerDay)
		err = nil
	} else if err == nil && s.planPilot.RaiseDailyLimits && s.planPilot.RaiseFrom != nil && ceiling == configured && *s.planPilot.RaiseFrom != configured {
		slog.Warn("[plan-pilot] the stored daily limits are the ones ARTEX_PLAN_DAILY_LIMITS_RAISE names as \"to\" (raised now or earlier; see chatgpt_plan_usage_ceiling_history). Remove the variable.",
			"account_daily_requests", ceiling.AccountPerDay, "system_daily_requests", ceiling.SystemPerDay)
	}
	if err != nil {
		slog.Error("[plan-pilot] the daily limits could not be recorded; live pilot mode is NOT enabled", "err", err)
		s.planPilot = nil
		return
	}
	if ceiling.AccountPerDay < configured.AccountPerDay || ceiling.SystemPerDay < configured.SystemPerDay {
		slog.Warn("[plan-pilot] this panel was started with daily limits above the ones stored in the database; the stored, lower limits apply. Raising them is a deliberate step: ARTEX_PLAN_DAILY_LIMITS_RAISE.",
			"configured_account", configured.AccountPerDay, "configured_system", configured.SystemPerDay, "stored_account", ceiling.AccountPerDay, "stored_system", ceiling.SystemPerDay)
	}
	slog.Warn("[plan-pilot] PLAN LIVE PILOT MODE IS ON: one supervised guarded task can send model requests to the ChatGPT plan endpoint with the connected account's OAuth token. Nothing is sent until the owner creates the task and confirms its start.",
		"endpoint", chatgptplan.OfficialEndpoints().Responses, "max_model_requests_per_task", s.planPilot.taskRequests(),
		"account_daily_requests", min(ceiling.AccountPerDay, configured.AccountPerDay), "system_daily_requests", min(ceiling.SystemPerDay, configured.SystemPerDay),
		"automatic_retries", 0, "tool_tier", s.planPilot.toolTier())
	s.planReplaySafeExtra = map[string]bool{planPilotHTTPTool: true}
	agent.SetWebFetchWithheld(func(ctx context.Context) bool {
		return s.planValidationTask(agent.RunInfoFrom(ctx).TaskID)
	})
	previous := agent.ToolResolve()
	agent.SetToolResolve(func(ctx context.Context, role string, base []actool.CoreTool) []actool.CoreTool {
		if s.planValidationTask(agent.RunInfoFrom(ctx).TaskID) {
			return s.planPilotTools(ctx, role, base)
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
		// MaxModelRequests sets the budget, up to the pilot maximum; 0 means
		// the default.
		MaxModelRequests int `json:"max_model_requests"`
		// ToolTier is the task's tool tier; omitted means 0. It cannot be
		// above the tier this process was started with.
		ToolTier int `json:"tool_tier"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	if body.ToolTier < 0 || body.ToolTier > s.planPilot.toolTier() {
		writeErr(w, 400, fmt.Sprintf("tool_tier must be between 0 and %d (the tier this panel was started with), or omitted", s.planPilot.toolTier()))
		return
	}
	if !s.planPilotTierUsable(body.ToolTier) {
		writeErr(w, 409, planPilotTierOfflineOnly(body.ToolTier))
		return
	}
	ceiling := s.planPilot.taskRequestsAt(body.ToolTier)
	target, terr := planValidationTarget(body.TargetURL)
	if !body.Consent || body.ProfileID <= 0 || terr != nil {
		writeErr(w, 400, "explicit consent, a ChatGPT plan model profile and one plain http target URL on a synthetic IP address (private, link-local, loopback or documentation range) are required")
		return
	}
	if body.MaxModelRequests < 0 || body.MaxModelRequests > ceiling {
		writeErr(w, 400, fmt.Sprintf("max_model_requests must be between 1 and %d, or omitted", ceiling))
		return
	}
	if body.MaxModelRequests == 0 {
		body.MaxModelRequests = min(planPilotDefaultModelRequests, ceiling)
		if body.ToolTier > 0 {
			// A task with read tools is prepared with its tier's ceiling.
			body.MaxModelRequests = ceiling
		}
	}
	description := "Supervised pilot. Make exactly one HTTP GET request to " + target + " with the " + planPilotHTTPTool + " tool, using that exact URL, then state the response body. Do nothing else."
	if body.ToolTier > 0 {
		description = "Supervised pilot. Make exactly one HTTP GET request to " + target + " with the " + planPilotHTTPTool + " tool, using that exact URL, then state the response body. The other tools offered only read this task's own records; use them if they help. Do nothing else."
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
	// The check and the creation are one step for every panel process.
	release, err := pg.AcquireChatGPTPlanAccountAdmission(ctx, cred.ID)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	defer release()
	if busy, err := s.planPilotAccountBusy(ctx, cred.ID, 0, true); err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	} else if busy != "" {
		writeErr(w, 409, busy)
		return
	}
	out, step, err := s.createGuardedSyntheticTask(r, actor, planSyntheticTask{
		Title:       "Plan live pilot task",
		Description: description,
		Goal:        "One HTTP GET of " + target + " was made with " + planPilotHTTPTool + " and its response body was stated",
		IP:          ip, ProfileID: profile.ID, HTTPTool: planPilotHTTPTool, MaxModelRequests: body.MaxModelRequests,
	})
	if err != nil {
		log.Printf("[plan-pilot] create failed at %s: %v", step, err)
		writeErr(w, 500, "pilot task not created: "+step)
		return
	}
	taskID, _ := out["task_id"].(int64)
	// The durable pilot record: the approved target and the single GET claim.
	if err := pg.CreateChatGPTPlanPilotTaskTier(ctx, taskID, target, ip, actor, body.ToolTier); err != nil {
		log.Printf("[plan-pilot] create failed at pilot record: %v", err)
		writeErr(w, 500, "pilot task not created: pilot record")
		return
	}
	// While this process lives, no other panel process starts the task.
	if mark, err := pg.HoldChatGPTPlanPilotPreparation(ctx, taskID); err != nil {
		log.Printf("[plan-pilot] task %d: preparation mark not taken: %v", taskID, err)
	} else {
		if st.prepared == nil {
			st.prepared = map[int64]*db.ChatGPTPlanPilotPreparation{}
			// The marks end with the panel: released when it shuts down.
			go func() {
				<-s.ctx.Done()
				st.mu.Lock()
				defer st.mu.Unlock()
				for id, m := range st.prepared {
					m.Release()
					delete(st.prepared, id)
				}
			}()
		}
		st.prepared[taskID] = mark
	}
	out["target_url"] = target
	out["model"], out["max_model_requests"] = profile.Model, body.MaxModelRequests
	out["endpoint"] = chatgptplan.OfficialEndpoints().Responses
	out["started"] = false
	out["tool_tier"] = body.ToolTier
	out["start_confirmation"] = planPilotConfirmation(taskID)
	log.Printf("[plan-pilot] task %d prepared for %s (run %v, model %s, target %s, budget %d, tool tier %d). No model request has been sent.", taskID, actor, out["run_id"], profile.Model, target, body.MaxModelRequests, body.ToolTier)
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
	s.planOwned.decide.Lock()
	defer s.planOwned.decide.Unlock()
	claimed, err := pg.ChatGPTPlanTaskHasClaims(r.Context(), taskID)
	held, herr := pg.ChatGPTPlanTaskHeld(r.Context(), taskID)
	if err != nil || herr != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if claimed {
		writeErr(w, 409, "the task has run before; a pilot task is started once")
		return
	}
	// A task prepared by a panel process that is still running is started
	// there. Only a task whose preparer is gone (a restart) is started here.
	if st.prepared[taskID] == nil {
		elsewhere, err := pg.ChatGPTPlanPilotPreparationHeld(r.Context(), taskID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		if elsewhere {
			writeErr(w, 409, "this task was prepared by another panel process that is still running; start it there")
			return
		}
	}
	if held {
		// Every guarded task is held when a panel starts. A task that was
		// prepared by an earlier process and never started has sent nothing
		// and run nothing: it can still be started, once, and the start then
		// goes through the same reconciliation as a resume. A task held for
		// any other reason has run before.
		usage, err := pg.ChatGPTPlanModelUsageOf(r.Context(), taskID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		if usage.Requests != 0 {
			writeErr(w, 409, "the task has run before; a pilot task is started once")
			return
		}
	}
	// The approved target, as recorded when the task was prepared, must still
	// be this owner's, synthetic and unused.
	pilot, err := pg.ChatGPTPlanPilotTaskOf(r.Context(), taskID)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if pilot == nil || pilot.PreparedBy != actor || pilot.Claimed {
		writeErr(w, 409, "the task has no unused approved pilot target")
		return
	}
	if canonical, err := planValidationTarget(pilot.TargetURL); err != nil || canonical != pilot.TargetURL {
		writeErr(w, 409, "the recorded pilot target is not a synthetic http URL")
		return
	}
	account, err := pg.ChatGPTPlanPilotAccount(r.Context(), taskID)
	if err != nil || account == 0 {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	// From the check to the task claim is one step for every panel process.
	release, err := pg.AcquireChatGPTPlanAccountAdmission(r.Context(), account)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	defer release()
	if limit := s.planPilotDailyLimitReached(r.Context(), account); limit != "" {
		writeErr(w, 409, limit)
		return
	}
	if busy, err := s.planPilotAccountBusy(r.Context(), account, taskID, false); err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	} else if busy != "" {
		writeErr(w, 409, busy)
		return
	}
	if err := s.bindPlanPilot(r, runID, taskID); err != nil {
		log.Printf("[plan-pilot] task %d: provider not bound: %v", taskID, err)
		writeErr(w, 409, "the task was not started: "+s.planBindRefusal(r, runID, taskID, err))
		return
	}
	if held {
		// Prepared before a restart: release the restart hold through the
		// reconciliation (which finds nothing to reconcile) and let it run.
		if _, err := s.resumeGuardedPlanTask(r, runID, taskID); err != nil {
			log.Printf("[plan-pilot] task %d: not started after the restart: %v", taskID, err)
			writeErr(w, 409, "the task prepared before the restart could not be started: "+planModelErrorReason(err))
			return
		}
	} else {
		s.engine.Run(s.ctx, task)
	}
	st.prepared[taskID].Release()
	delete(st.prepared, taskID)
	log.Printf("[plan-pilot] task %d STARTED by %s: live model requests are now possible, within the task's budget (ceiling %d, tool tier %d)", taskID, actor, s.planPilot.taskRequestsAt(pilot.ToolTier), pilot.ToolTier)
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
	// The tools of the task are those of its stored tier. A task this panel
	// was not started for (a higher tier) is not bound at all: this is the
	// one place every start and every resume passes.
	pilot, err := s.m.pg.ChatGPTPlanPilotTaskOf(r.Context(), taskID)
	if err != nil {
		return err
	}
	if pilot == nil {
		return errors.New("the task is not a live pilot task")
	}
	if s.planPilotTierRefusal(pilot) != "" {
		return errPlanPilotTier
	}
	toolTier := pilot.ToolTier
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
	// An access token lives about an hour; a refresh token much longer. An
	// expired access token is the ordinary state of an account that was not
	// used for a while, not a withdrawn consent, and the task claim below
	// requires a current one. It is refreshed here, through the account's own
	// OAuth client, as the provider would on its first request. A refresh
	// that fails is reported as what it is.
	if err := s.refreshPlanCredential(r.Context(), s.m.pg, cred, false); err != nil {
		return &planAccountTokenError{cause: err}
	}
	// The grant carries the scopes the account was actually granted, as stored
	// from its last token response, not an assumed set.
	base, err := chatgptplan.NewProductionProvider(chatgptplan.ProductionConfig{
		HTTP:      s.planPilotHTTP,
		Grant:     chatgptplan.PrototypeGrant{AccountID: a.AccountID, OwnerSubject: actor, ActorSubject: actor, Consent: true, Scopes: cred.Scopes, Model: a.Model},
		Token:     token,
		ClientID:  cred.ClientID,
		AdmitTool: func(name string) bool { return planPilotTierAdmits(toolTier, name) },
		// What each response looked like, without content, for the
		// conformance tests. A shape that cannot be stored is not an error of
		// the request.
		// The second request after a 401 and a refresh is a model request
		// like any other: budget, daily limits, ledger.
		Resend: func(ctx context.Context) error {
			return agent.CountResend(ctx, chatgptplan.LabelUnauthorizedBeforeRefresh)
		},
		Shape: func(shape chatgptplan.ResponseShape) {
			events := make([]db.ChatGPTPlanShapeEvent, len(shape.Events))
			for n, e := range shape.Events {
				events[n] = db.ChatGPTPlanShapeEvent{Type: e.Type, Count: e.Count, Bytes: e.Bytes}
			}
			saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := s.m.pg.RecordChatGPTPlanResponseShape(saveCtx, db.ChatGPTPlanResponseShape{TaskID: taskID, AccountID: a.AccountID, Model: a.Model,
				HTTPStatus: shape.HTTPStatus, Outcome: shape.Outcome, Label: shape.Label, EventCount: shape.EventCount, TotalBytes: shape.TotalBytes, Events: events}); err != nil {
				slog.Warn("[plan-live] response shape not recorded", "task", taskID, "err", err)
			}
		},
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
	// Every request of this task goes to the live route: it is counted
	// against the daily limits and entered in the usage ledger as live.
	own.cont.Route = db.ChatGPTPlanRouteLive
	own.cont.Limits = s.planPilot.requestLimits()
	own.cont.FailureKind = chatgptplan.FailureLabel
	// Automatic retries are off for live requests: planPilotRetries is zero
	// unless a test sets it, and nothing in the environment, a setting or a
	// request can set it.
	own.cont.TemporaryRetries = s.planPilotRetries
	own.cont.Retryable = chatgptplan.RetryableTemporary
	own.cont.RetryDelay = s.planPilotRetryDelay
	s.planOwned.mu.Unlock()
	provider := own.cont.Provider(base)
	tx := transcript.NewStore(filepath.Join(s.m.dir, "transcripts"))
	planner := agent.NewPlanner(provider, a.Model, s.m.dir, tx, 100000, 6)
	worker := agent.NewWorker(provider, a.Model, s.m.dir, tx, 100000, 6, s.m.HostTools()...)
	planner.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	worker.SetFindingRecorder(s.taskAgentEvidenceStore(task.ID))
	planner.SetEmptyRoundFinal(s.planPilotFinished)
	planner.SetRoundWithheld(s.planPilotRoundWithheld)
	vs := &s.planValidationRT
	vs.mu.Lock()
	if vs.agents == nil {
		vs.agents = map[string]*planValidationAgents{}
	}
	vs.agents[id] = &planValidationAgents{pl: planner, wk: worker}
	vs.mu.Unlock()
	return nil
}

// planAccountTokenError is a failed refresh of the account's access token
// before a start or a resume.
type planAccountTokenError struct{ cause error }

func (e *planAccountTokenError) Error() string {
	return "the account's access token has expired and could not be refreshed: " + planModelErrorReason(e.cause)
}
func (e *planAccountTokenError) Unwrap() error { return e.cause }

// planBindRefusal says, for the operator, why a start or a resume was not
// given its provider. "Not authorized" has several causes with different
// remedies; the database is asked which one applies instead of naming all of
// them. Nothing here returns a credential, upstream text or another owner's
// data.
func (s *Server) planBindRefusal(r *http.Request, runID uuid.UUID, taskID int64, err error) string {
	var token *planAccountTokenError
	switch {
	case errors.As(err, &token):
		return token.Error() + ". Reconnect the ChatGPT account if this persists; the task's consent is not affected."
	case errors.Is(err, db.ErrChatGPTPlanTaskClaimed):
		return "another panel process owns the task"
	case errors.Is(err, errPlanPilotTier):
		if pilot, perr := s.m.pg.ChatGPTPlanPilotTaskOf(r.Context(), taskID); perr == nil && pilot != nil {
			if reason := s.planPilotTierRefusal(pilot); reason != "" {
				return reason
			}
		}
		return errPlanPilotTier.Error() + "; a task runs only with the tools it was prepared with"
	case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
		why, derr := s.m.pg.ChatGPTPlanRunRefusal(r.Context(), runID, taskID, s.approver(r), s.pwdVersion.Load())
		if derr != nil {
			return "the task's authorization could not be read"
		}
		return planRunRefusalText(why)
	}
	return "the live provider could not be bound: " + planModelErrorReason(err)
}

// planRunRefusalText is the operator's sentence for a refusal code.
func planRunRefusalText(code string) string {
	switch code {
	case db.PlanRefusalNotOwner:
		return "this task belongs to another user"
	case db.PlanRefusalConsentRevoked:
		return "consent for this task was revoked; a revoked consent cannot be renewed"
	case db.PlanRefusalConsentExpired:
		return "consent for this task has expired; renew it and try again"
	case db.PlanRefusalSessionChanged:
		return "consent for this task was given under an earlier password; renew it and try again"
	case db.PlanRefusalAccountGone:
		return "the task's ChatGPT account is no longer connected"
	case db.PlanRefusalAccountDisconnected:
		return "the task's ChatGPT account has no usable tokens; reconnect it"
	case db.PlanRefusalAccountScopes:
		return "the task's ChatGPT account no longer has the plan usage scopes; reconnect it and grant plan usage"
	case db.PlanRefusalAccessTokenExpired:
		return "the account's access token has expired; refresh or reconnect the ChatGPT account. The task's consent is not affected"
	case db.PlanRefusalProfileChanged:
		return "the task's model profile no longer matches its account and model"
	case db.PlanRefusalNone:
		return "the task's authorization is current, but the request was refused; try again"
	}
	return "the task's authorization could not be established"
}

// planPilotDailyLimitReached says which daily limit has no request left for
// an account, or "". A request is still checked when it is sent; this keeps a
// start or a resume from being accepted when it could not ask anything.
func (s *Server) planPilotDailyLimitReached(ctx context.Context, accountID int64) string {
	limits, err := s.m.pg.ChatGPTPlanEffectiveLimits(ctx, s.planPilot.requestLimits())
	if err != nil {
		return "the daily limits could not be read"
	}
	account, system, err := s.m.pg.ChatGPTPlanLiveUsageToday(ctx, accountID)
	if err != nil {
		return "today's usage could not be read"
	}
	if limits.AccountPerDay > 0 && account >= limits.AccountPerDay {
		return (&db.ChatGPTPlanLimitError{Scope: "account_day", Used: account, Limit: limits.AccountPerDay}).Error()
	}
	if limits.SystemPerDay > 0 && system >= limits.SystemPerDay {
		return (&db.ChatGPTPlanLimitError{Scope: "system_day", Used: system, Limit: limits.SystemPerDay}).Error()
	}
	return ""
}

// planPilotTierOfflineOnly is the refusal of a tier that is not released for
// live model requests.
func planPilotTierOfflineOnly(tier int) string {
	return fmt.Sprintf("tool tier %d is validated offline only: it is not released for live model requests, and this panel sends them to the live endpoint (the highest live tier is %d)", tier, planPilotLiveMaxToolTier)
}

// errPlanPilotTier is a task whose stored tool tier this process does not run.
var errPlanPilotTier = errors.New("this panel does not run a task of the task's tool tier")

// planPilotTierRefusal says why this process does not run a pilot task of the
// stored tier, or "". A task is run with exactly the tools it was prepared
// with: a panel started with a lower tier does not run it with fewer, and no
// panel runs it with more.
func (s *Server) planPilotTierRefusal(pilot *db.ChatGPTPlanPilotTask) string {
	if s.planPilotTierUsable(pilot.ToolTier) {
		return ""
	}
	if pilot.ToolTier >= 0 && pilot.ToolTier <= s.planPilot.toolTier() {
		return planPilotTierOfflineOnly(pilot.ToolTier)
	}
	return fmt.Sprintf("the task was prepared with tool tier %d and this panel was started with tier %d (ARTEX_PLAN_PILOT_TOOL_TIER); a task runs only with the tools it was prepared with", pilot.ToolTier, s.planPilot.toolTier())
}

// planPilotResumeBlocked says why a live task cannot be resumed, from the
// database, or "" when a resume may be attempted. It does not replace the
// reconciliation of the resume itself.
func (s *Server) planPilotResumeBlocked(ctx context.Context, taskID int64) string {
	pg := s.m.pg
	pilot, err := pg.ChatGPTPlanPilotTaskOf(ctx, taskID)
	if err != nil {
		return "the pilot record could not be read"
	}
	if pilot == nil {
		return "this task is not a live pilot task; this panel runs only those"
	}
	if reason := s.planPilotTierRefusal(pilot); reason != "" {
		return reason
	}
	stored, err := pg.GetTask(taskID)
	if err != nil || stored == nil {
		return "the task could not be read"
	}
	if db.IsTerminal(stored.Status) {
		return "the task is finished (" + stored.Status + "); a finished task is not run again"
	}
	started, err := pg.ChatGPTPlanTaskHasClaims(ctx, taskID)
	if err != nil {
		return "the task's start record could not be read"
	}
	if !started {
		return "the task was never started; start it with the pilot start request instead of resuming it"
	}
	// A live task's budget is never extended, so a task that has used it up
	// would stop again before asking the model anything.
	usage, err := pg.ChatGPTPlanModelUsageOf(ctx, taskID)
	if err != nil {
		return "the task's model request usage could not be read"
	}
	if usage.Exhausted {
		return fmt.Sprintf("the task has used its model request budget (%d of %d); a live task's budget is not extended", usage.Requests, usage.Limit)
	}
	account, err := pg.ChatGPTPlanPilotAccount(ctx, taskID)
	if err != nil || account == 0 {
		return "the task's account could not be read"
	}
	if limit := s.planPilotDailyLimitReached(ctx, account); limit != "" {
		return limit
	}
	busy, err := s.planPilotAccountBusy(ctx, account, taskID, false)
	if err != nil {
		return "the account's other live tasks could not be read"
	}
	return busy
}

// planPilotFinished decides whether a pilot task is over when its planner
// answered without dispatching anything. The pilot planner has no tool that
// declares a goal met, so without this every pilot ends on its budget. The
// answer comes from host records only: the single GET was claimed, dispatched
// and completed without error, the intent that made it is done, and nothing
// is ready or running. What the model wrote is not consulted. On any doubt
// the answer is no, and the ordinary recovery (and the budget) applies.
// Done here means the bounded workflow ended, not that anything was proven:
// the goal node is left open and the reason says so.
func (s *Server) planPilotFinished(ctx context.Context, taskID int64) (bool, string) {
	delivered, err := s.m.pg.ChatGPTPlanPilotGETDelivered(ctx, taskID)
	if err != nil || !delivered {
		return false, ""
	}
	t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok || t.Store == nil {
		return false, ""
	}
	snap, err := t.Store.PlanningSnapshot(ctx)
	if err != nil || snap.Ready > 0 || snap.Running > 0 {
		return false, ""
	}
	return true, planPilotFinishedReason
}

// planPilotRoundWithheld keeps the pilot's planner from asking the model while
// the task's intent is waiting for a worker or being worked. The planner has
// nothing to decide then, and the round would spend one of the task's few
// model requests: after a restart the engine wakes the planner once, with the
// intent still in flight. Decided from the exploration records only.
func (s *Server) planPilotRoundWithheld(ctx context.Context, taskID int64) bool {
	t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok || t.Store == nil {
		return false
	}
	snap, err := t.Store.PlanningSnapshot(ctx)
	return err == nil && (snap.Ready > 0 || snap.Running > 0)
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
		for _, f := range [][2]string{{"code", api.Code}, {"param", api.Param}, {"shape", api.BodyShape},
			{"content-type header", api.ContentTypeHeader}, {"media type", api.MediaType}, {"body format", api.BodyFormat}, {"stream start", api.StreamStart},
			{"request", api.RequestID}} {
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
