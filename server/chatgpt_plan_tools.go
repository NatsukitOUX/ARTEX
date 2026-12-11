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
