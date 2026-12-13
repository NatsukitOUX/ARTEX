package server

import (
	"log"
	"sort"
	"strings"
	"sync"

	actool "github.com/Autumn-27/norma/tool"
)

// planToolClass says how a tool of ARTEX's own set behaves on the guarded
// ChatGPT Plan path. The class decides two things: whether the tool is offered
// to the model at all, and whether its body may be entered again after a panel
// restart interrupted it.
type planToolClass int

const (
	// planToolRefused: never offered on the guarded path.
	planToolRefused planToolClass = iota
	// planToolRead: reads ARTEX state or the task's files only. Entering it
	// again after an interruption is harmless.
	planToolRead
	// planToolState: writes ARTEX's own state (graph, findings, planning
	// records). It is journaled; an interrupted entry is of unknown outcome and
	// holds the task, because the write may or may not have happened.
	planToolState
	// planToolSandbox: acts only through the sandbox dispatch, which has its
	// own journal, human approval, runner receipt and capture lineage. Before
	// the dispatch it has done nothing, so it may be entered again.
	planToolSandbox
)

// planGuardedTools is the admission table. A tool that is not listed is
// refused. Nothing here is offered to a model unless a guarded task runs,
// which today only plan validation mode can start.
//
// Deliberately absent, each for a stated reason:
//   - WebFetch, WebSearch, web_search: they send requests from the panel, not
//     from the task's sandbox, so they bypass the scoped egress proxy, the
//     runner receipt and the capture lineage.
//   - add_task_scope, add_company_scope: the model must not widen the scope
//     its own consent and approvals were given for.
//   - Write, Edit, MultiEdit: file writes have no receipt or replay
//     classification yet.
//   - shell_open, shell_send, Monitor, background tasks: long-lived processes
//     outlive the capture capability and a single runner execution.
//   - Skill, ExecuteExtraTool, mcp__*, custom tools, browser tools: third-party
//     code and deferred dispatch with no continuation classification.
var planGuardedTools = map[string]planToolClass{
	// Graph and task state, read only.
	"graph_overview": planToolRead, "list_findings": planToolRead, "list_facts": planToolRead,
	"node_detail": planToolRead, "list_goals": planToolRead, "list_assets": planToolRead,
	"list_companies": planToolRead, "list_untested_assets": planToolRead,
	"knowledge_lookup": planToolRead, "expand_digest": planToolRead,
	"get_worker_output": planToolRead, "get_worker_trace": planToolRead,
	"search_all_worker_traces": planToolRead, "lease_status": planToolRead,
	"list_planning_continuations": planToolRead, "get_finding_traffic": planToolRead,
	"traffic_search": planToolRead, "traffic_get": planToolRead,
	// The task's own files, read only.
	"Read": planToolRead, "LS": planToolRead, "Glob": planToolRead, "Grep": planToolRead,
	// ARTEX state writes.
	"add_intent": planToolState, "prove_goal": planToolState, "report_finding": planToolState,
	"record_fact": planToolState, "upsert_hypothesis": planToolState, "record_capability": planToolState,
	"report_planning_wait": planToolState, "TodoWrite": planToolState,
	// The one tool that acts on a target, through the sandbox dispatch.
	"Bash": planToolSandbox,
}

func planToolAdmitted(name string) bool { return planGuardedTools[name] != planToolRefused }

var planToolDropLog sync.Map

// planGuardedToolSet keeps the admitted tools of base, in order. The names it
// drops are logged once per role, so an operator can see what a guarded task
// was not given.
func planGuardedToolSet(role string, base []actool.CoreTool) []actool.CoreTool {
	out := make([]actool.CoreTool, 0, len(base))
	var dropped []string
	for _, tool := range base {
		if planToolAdmitted(tool.Name()) {
			out = append(out, tool)
		} else {
			dropped = append(dropped, tool.Name())
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		line := strings.Join(dropped, ",")
		if _, seen := planToolDropLog.LoadOrStore(role+"|"+line, true); !seen {
			log.Printf("[plan] guarded %s tool set: %d admitted; not offered: %s", role, len(out), line)
		}
	}
	return out
}

// Tool tiers of a live pilot task.
//
// The admission table above has only ever been driven by the mock provider of
// plan validation mode. A live pilot task is offered far less, and what it is
// offered is decided here, by the tier it was prepared with:
//
//   - tier 0: add_intent for the planner, the single approved GET for the
//     worker. This is the pilot of Phases 19 and 20A to 20C, unchanged.
//   - tier 1: tier 0 plus read-only tools over the task's own records.
//
// The table narrows what the agent already has: the worker's own tool set has
// no graph reads, so the worker's tier 1 is the two traffic tools.
//
// A tool is offered only when it is in this table for the role and tier AND
// in planGuardedTools as a read tool. Nothing in a tier writes ARTEX state
// (record_fact is not here), reads files (Read, LS, Glob, Grep are not here),
// or adds a way to act on a target: the worker's only sandbox action at
// every tier is the pilot's fixed GET.
//
// Left out although the guarded table admits them, because they are not
// local to one task or return large texts: knowledge_lookup, list_companies,
// list_assets, list_untested_assets, get_worker_trace,
// search_all_worker_traces, expand_digest, get_finding_traffic, the lease and
// planning tools.
const (
	// planPilotMaxToolTier is the highest tier this build accepts.
	planPilotMaxToolTier = 1
	// planPilotLiveMaxToolTier is the highest tier released for a panel that
	// sends live model requests. A tier above it exists for offline
	// validation only: it cannot be configured from the environment, and a
	// panel whose provider is not on a test transport neither prepares nor
	// runs a task of that tier. Raising this constant is the release of a
	// tier for live use; it is a code change with its own review, not a
	// setting.
	planPilotLiveMaxToolTier = 0
)

// planPilotTierTools maps role and tool name to the lowest tier that offers
// the tool. The two tier-0 tools are the pilot's own and are not in
// planGuardedTools (fixture_http_get is built by the pilot itself).
var planPilotTierTools = map[string]map[string]int{
	"planner": {
		"add_intent":     0,
		"graph_overview": 1, "list_goals": 1, "list_facts": 1, "list_findings": 1,
		"node_detail": 1, "get_worker_output": 1,
	},
	"worker": {
		planPilotHTTPTool: 0,
		"traffic_search":  1, "traffic_get": 1,
	},
}

// planPilotTierOffers reports whether a pilot task of the given tier offers
// the tool to the role. A tier outside 0..planPilotMaxToolTier offers what
// tier 0 does: an unknown tier never widens anything.
func planPilotTierOffers(tier int, role, name string) bool {
	if tier < 0 || tier > planPilotMaxToolTier {
		tier = 0
	}
	min, listed := planPilotTierTools[role][name]
	if !listed || min > tier {
		return false
	}
	// Above tier 0 only read tools of the guarded table are ever offered.
	return min == 0 || planGuardedTools[name] == planToolRead
}

// planPilotTierAdmits is the provider-side admission of a pilot task: the
// tools of either role at the task's tier, and the loop's scratch list.
func planPilotTierAdmits(tier int, name string) bool {
	return name == "TodoWrite" || planPilotTierOffers(tier, "planner", name) || planPilotTierOffers(tier, "worker", name)
}

// planPilotTierRequests is the ceiling of a pilot task's model request
// budget at each tier. Tier 0 keeps the pilot's five. Tier 1 has room for
// reads: the shortest tier-1 workflow that uses a read tool in each agent
// takes seven requests, and a ceiling without slack turns any extra round
// into a hold (task 8).
var planPilotTierRequests = [planPilotMaxToolTier + 1]int{planPilotMaxModelRequests, 8}
