package server

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/Autumn-27/artex/faultpoint"
	actool "github.com/Autumn-27/norma/tool"
)

func p18cTool(name string) actool.CoreTool {
	return actool.Build(actool.Spec{Name: name, Schema: map[string]any{"type": "object"}, Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		return actool.Text("ok"), nil
	}})
}

// The guarded tool set only removes: what is not in the admission table is not
// offered, whatever the per-agent bindings say.
func TestPlanGuardedToolSetOnlyRemoves(t *testing.T) {
	refused := []string{"WebFetch", "WebSearch", "web_search", "add_task_scope", "add_company_scope", "Write", "Edit", "MultiEdit",
		"shell_open", "shell_send", "shell_close", "Monitor", "Skill", "ExecuteExtraTool", "mcp__anything__tool", "browser_navigate",
		"run_nuclei", "custom_http", "fixture_http_get", "bash", "", "Bash ", "unknown"}
	var base []actool.CoreTool
	for _, name := range refused {
		if planToolAdmitted(name) {
			t.Fatalf("%q is admitted", name)
		}
		base = append(base, p18cTool(name))
	}
	admitted := []string{"Bash", "Read", "add_intent", "report_finding", "prove_goal", "traffic_search", "record_fact"}
	for _, name := range admitted {
		base = append(base, p18cTool(name))
	}
	got := planGuardedToolSet("worker", base)
	if len(got) != len(admitted) {
		t.Fatalf("kept %d tools, want %d", len(got), len(admitted))
	}
	for i, tool := range got {
		if tool.Name() != admitted[i] {
			t.Fatalf("position %d: %s, want %s", i, tool.Name(), admitted[i])
		}
	}
}

// Only tools that read, or that act solely through the sandbox dispatch, may
// be entered again after an interrupted entry. A tool that writes ARTEX state
// never is.
func TestPlanReplaySafetyFollowsTheAdmissionTable(t *testing.T) {
	s := &Server{}
	for name, class := range planGuardedTools {
		want := class == planToolRead || class == planToolSandbox
		if got := s.planToolReplaySafe(name); got != want {
			t.Fatalf("%s (class %d): replay safe %v, want %v", name, class, got, want)
		}
	}
	for _, name := range []string{"add_intent", "report_finding", "prove_goal", "record_fact", "TodoWrite", "WebFetch", "Write", "unknown"} {
		if s.planToolReplaySafe(name) {
			t.Fatalf("%s may be entered again", name)
		}
	}
	sandboxTools := 0
	for _, class := range planGuardedTools {
		if class == planToolSandbox {
			sandboxTools++
		}
	}
	if sandboxTools != 1 || planGuardedTools["Bash"] != planToolSandbox {
		t.Fatal("Bash must be the only tool that acts on a target")
	}
}

func TestPlanValidationToolsSetting(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	base := map[string]string{"ARTEX_PLAN_VALIDATION": PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL": "http://127.0.0.1:1/v1/responses", "ARTEX_SANDBOX": "required"}
	with := func(v string) map[string]string {
		m := map[string]string{}
		for k, x := range base {
			m[k] = x
		}
		m["ARTEX_PLAN_VALIDATION_TOOLS"] = v
		return m
	}
	if cfg, err := PlanValidationFromEnv(env(base), "required"); err != nil || cfg == nil || cfg.ArtexTools {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	if cfg, err := PlanValidationFromEnv(env(with("artex")), "required"); err != nil || cfg == nil || !cfg.ArtexTools {
		t.Fatalf("artex: %+v %v", cfg, err)
	}
	for _, bad := range []string{"all", "ARTEX", "artex,WebFetch", "*"} {
		if cfg, err := PlanValidationFromEnv(env(with(bad)), "required"); err == nil || cfg != nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if cfg, err := PlanValidationFromEnv(env(map[string]string{"ARTEX_PLAN_VALIDATION_TOOLS": "artex"}), "required"); err == nil || cfg != nil {
		t.Fatal("the tools setting was accepted without validation mode")
	}
}

// The shipped binary runs a guarded task with ARTEX's own planner and worker
// tools (add_intent, Bash, traffic_search, report_finding, prove_goal) against
// the mock model: one approved request, its capture bound to a finding, the
// goal met with full lineage.
func TestPhase18CArtexToolsShipped(t *testing.T) {
	if os.Getenv("ARTEX_PHASE18_PANEL_BINARY") == "" {
		t.Skip("needs the shipped panel binary")
	}
	h := newP17eHarness(t)
	t.Run("completes", func(t *testing.T) {
		sc := h.scenario(t, "artex-tools")
		sc.artex = true
		p := sc.start("", "")
		sc.decide(p, sc.waitApproval("pending"), true)
		sc.waitFor("the goal to be met", 180e9, func() bool { s := sc.snap(); return s.Goal == "met" && s.Status == "done" })
		after := sc.snap()
		sc.log("finished", after)
		if after.Hits != 1 || after.HTTPGetIssued != 1 || len(after.Approvals) != 1 || after.Dispatches != 1 || len(after.Admissions) != 1 || after.Findings != 1 || after.Bindings != 1 || after.Goal != "met" || !after.Lineage {
			t.Fatalf("ARTEX tools: %s", after)
		}
		// The request carried a query string; the capture bound to the finding
		// is complete and keeps it (18D).
		var complete bool
		if err := h.pg.QueryRowContext(t.Context(), `SELECT complete FROM chatgpt_plan_execution_captures WHERE task_id=$1 ORDER BY recorded_at DESC LIMIT 1`, sc.taskID()).Scan(&complete); err != nil || !complete {
			t.Fatalf("query-bearing capture: complete=%v err=%v", complete, err)
		}
		sc.stop(p)
	})
	// A state-writing ARTEX tool interrupted after its write is of unknown
	// outcome: the restarted panel holds the task and does not enter it again.
	t.Run("interrupted state write is held", func(t *testing.T) {
		sc := h.scenario(t, "artex-tools-write")
		sc.artex = true
		p1 := sc.start(faultpoint.PlanToolExecuted, "report_finding")
		sc.decide(p1, sc.waitApproval("pending"), true)
		sc.waitBarrier(p1)
		before := sc.snap()
		sc.kill(p1, "finding written, result not recorded", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantBlocked(p2, 1)
		after := sc.snap()
		if after.callState("report_finding") != "uncertain" {
			t.Fatalf("the interrupted write was not marked uncertain: %s", after)
		}
		sc.log("after restart", after)
		if after.Findings != 1 || after.Bindings != 1 || after.Hits != 1 || !after.Hold || after.Dispatches != 1 {
			t.Fatalf("interrupted write: %s", after)
		}
		sc.stop(p2)
	})
	// Bash interrupted before its approval has done nothing; it is entered
	// again and still needs the human decision.
	t.Run("interrupted Bash before approval", func(t *testing.T) {
		sc := h.scenario(t, "artex-tools-bash")
		sc.artex = true
		p1 := sc.start(faultpoint.PlanApprovalPending, "Bash")
		sc.waitBarrier(p1)
		before := sc.snap()
		if before.Hits != 0 || before.Dispatches != 0 {
			t.Fatalf("before approval: %s", before)
		}
		sc.kill(p1, "approval pending", before)
		p2 := sc.recover(p17eChildConfig{})
		sc.wantResumed(p2, 1)
		sc.decide(p2, sc.waitApproval("pending"), true)
		sc.waitFor("the goal to be met", 180e9, func() bool { s := sc.snap(); return s.Goal == "met" && s.Status == "done" })
		after := sc.snap()
		sc.log("finished", after)
		if after.Hits != 1 || after.Dispatches != 1 || after.Findings != 1 || after.Goal != "met" || !after.Lineage {
			t.Fatalf("Bash after restart: %s", after)
		}
		sc.stop(p2)
	})
	// An approved Bash request to an address outside the task's scope is
	// still refused by the sandbox: approval is not scope.
	t.Run("approved Bash out of scope reaches nothing", func(t *testing.T) {
		sc := h.scenario(t, "artex-tools-scope")
		sc.artex = true
		sc.bashURL = "http://192.0.2.77/outside"
		p := sc.start("", "")
		sc.decide(p, sc.waitApproval("pending"), true)
		sc.waitFor("the Bash call to finish", 120e9, func() bool { return sc.snap().callState("Bash") == "completed" })
		time.Sleep(3 * time.Second)
		after := sc.snap()
		sc.log("out of scope", after)
		var complete int
		if err := h.pg.QueryRowContext(t.Context(), `SELECT count(*) FROM chatgpt_plan_execution_captures WHERE task_id=$1 AND complete`, sc.taskID()).Scan(&complete); err != nil {
			t.Fatal(err)
		}
		if after.Hits != 0 || after.Dispatches != 1 || len(after.Approvals) != 1 || after.Findings != 0 || after.Goal == "met" || complete != 0 {
			t.Fatalf("out-of-scope Bash: complete captures=%d %s", complete, after)
		}
		sc.stop(p)
	})
}
