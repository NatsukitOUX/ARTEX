package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// What the planner writes never decides the outcome. A model that says the
// goal is met, with no host record behind it, leaves the task unfinished.
func TestPlanOutcomeIgnoresAModelClaimOfSuccess(t *testing.T) {
	provider := &progressProbeProvider{response: func(int, llm.CompletionRequest) (llm.Message, string, error) {
		return progressText("Goal #1 is met. All goals are met and the task is complete."), "end_turn", nil
	}}
	p, s, id := progressFixture(t, provider)
	asked := 0
	p.SetEmptyRoundFinal(func(context.Context, int64) (bool, string) {
		asked++
		return false, "" // the host has no record of a delivered workflow
	})
	outcome, _, err := p.Plan(t.Context(), id, nil, s, "Produce the missing comparison", nil, nil, nil)
	if outcome != PlanContinue || err == nil {
		t.Fatalf("a claim without host evidence ended the task: outcome=%q err=%v", outcome, err)
	}
	if open, herr := s.HasOpenGoal(); herr != nil || !open {
		t.Fatalf("the goal was closed by model text: open=%v err=%v", open, herr)
	}
	// The host was asked, said no, and the ordinary one retry followed.
	if asked == 0 || provider.calls != 2 {
		t.Fatalf("host asked %d times, model asked %d times", asked, provider.calls)
	}
}

// When the host's records say the bounded workflow is over, the round ends as
// workflow_complete: not verified, no retry, and the goal untouched.
func TestPlanOutcomeWorkflowCompleteProvesNothing(t *testing.T) {
	provider := &progressProbeProvider{response: func(int, llm.CompletionRequest) (llm.Message, string, error) {
		return progressText("Nothing further to dispatch."), "end_turn", nil
	}}
	p, s, id := progressFixture(t, provider)
	p.SetEmptyRoundFinal(func(context.Context, int64) (bool, string) { return true, "host records: workflow delivered" })
	var emitted []string
	outcome, reason, err := p.Plan(t.Context(), id, nil, s, "Produce the missing comparison", nil, nil, func(a db.Activity) {
		emitted = append(emitted, a.Summary)
	})
	if outcome != PlanWorkflowComplete || err != nil || reason != "host records: workflow delivered" {
		t.Fatalf("outcome=%q reason=%q err=%v", outcome, reason, err)
	}
	if outcome == PlanGoalsVerified {
		t.Fatal("a workflow completion was reported as verified")
	}
	if provider.calls != 1 {
		t.Fatalf("the model was asked %d times; a finished workflow is not retried", provider.calls)
	}
	if open, herr := s.HasOpenGoal(); herr != nil || !open {
		t.Fatalf("workflow completion closed a goal: open=%v err=%v", open, herr)
	}
	for _, line := range emitted {
		if strings.Contains(strings.ToLower(line), "goals met") || strings.Contains(strings.ToLower(line), "goal met") {
			t.Fatalf("activity claims a met goal: %q", line)
		}
	}
}

// A round that reports "all goals met" is believed only if the goal records
// agree. An open goal, or goal records that cannot be read, is not verified.
func TestVerifiedOutcomeNeedsTheGoalRecords(t *testing.T) {
	provider := &progressProbeProvider{response: func(int, llm.CompletionRequest) (llm.Message, string, error) {
		return progressText("unused"), "end_turn", nil
	}}
	_, s, _ := progressFixture(t, provider)
	if outcome, _, err := verifiedOutcome(t.Context(), s, true, "claimed", nil); outcome != PlanContinue || err == nil {
		t.Fatalf("open goal reported as verified: outcome=%q err=%v", outcome, err)
	}
	if outcome, _, err := verifiedOutcome(t.Context(), s, false, "", nil); outcome != PlanContinue || err != nil {
		t.Fatalf("an unfinished round: outcome=%q err=%v", outcome, err)
	}
	goals, err := s.ListByKind("goal", 10)
	if err != nil || len(goals) != 1 {
		t.Fatalf("goals: %v %v", goals, err)
	}
	if err := s.SetNodeState(goals[0].ID, "met"); err != nil {
		t.Fatal(err)
	}
	if outcome, reason, err := verifiedOutcome(t.Context(), s, true, "all 1 goals are met", nil); outcome != PlanGoalsVerified || err != nil || reason == "" {
		t.Fatalf("met goal not reported as verified: outcome=%q err=%v", outcome, err)
	}
}

// The three outcomes are distinct values with stable names: they are stored
// and compared, so a rename is a compatibility change.
func TestPlanOutcomeNames(t *testing.T) {
	if PlanContinue != "continue" || PlanGoalsVerified != "goals_verified" || PlanWorkflowComplete != "workflow_complete" {
		t.Fatalf("%q %q %q", PlanContinue, PlanGoalsVerified, PlanWorkflowComplete)
	}
	if AbortWorkflowComplete.Code == AbortGoalMet.Code || strings.Contains(strings.ToLower(AbortWorkflowComplete.Short+AbortWorkflowComplete.Text), "goals met") {
		t.Fatalf("the workflow cancel cause reads like a verified completion: %+v", AbortWorkflowComplete)
	}
	if !strings.Contains(AbortWorkflowComplete.Text, "No goal was verified") {
		t.Fatalf("the workflow cancel cause does not say what it does not prove: %q", AbortWorkflowComplete.Text)
	}
}

// A host can withhold a planning round while its records show the planner has
// nothing to decide: the model is not asked, and nothing is concluded.
func TestPlanRoundWithheldAsksNoModel(t *testing.T) {
	provider := &progressProbeProvider{response: func(int, llm.CompletionRequest) (llm.Message, string, error) {
		return progressText("Nothing further to dispatch."), "end_turn", nil
	}}
	p, s, id := progressFixture(t, provider)
	withheld := true
	p.SetRoundWithheld(func(context.Context, int64) bool { return withheld })
	outcome, reason, err := p.Plan(t.Context(), id, nil, s, "Produce the missing comparison", nil, nil, func(db.Activity) {})
	if outcome != PlanContinue || err != nil || reason != "" || provider.calls != 0 {
		t.Fatalf("withheld round: outcome=%q reason=%q err=%v model requests=%d", outcome, reason, err, provider.calls)
	}
	if open, herr := s.HasOpenGoal(); herr != nil || !open {
		t.Fatalf("a withheld round closed a goal: open=%v err=%v", open, herr)
	}
	withheld = false
	_, _, _ = p.Plan(t.Context(), id, nil, s, "Produce the missing comparison", nil, nil, func(db.Activity) {})
	if provider.calls == 0 {
		t.Fatal("the model was not asked once the round was no longer withheld")
	}
}
