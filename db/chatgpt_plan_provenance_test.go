package db

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPlanIncompleteProvenanceCannotVerify(t *testing.T) {
	d, task, intent, _, credential := planActionFixture(t)
	t.Cleanup(func() { d.DeleteFindingsByTask(task.ID) })
	ctx := t.Context()
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, uuid.NewString(), strings.Repeat("a", 64), 1); err != nil {
		t.Fatal(err)
	}
	if err := d.AssessChatGPTPlanAction(ctx, task.ID, intent, "ARTEX", 1, "confirmed_completed", "synthetic target counter inspected"); err != nil {
		t.Fatal(err)
	}
	store := d.Exploration(task.ExplorationID)
	in := RecordFindingInput{TaskID: task.ID, ExplorationID: task.ExplorationID, IntentID: intent, Worker: "fixture", Name: "unverified observation", Severity: "low"}
	var finding *RecordedFinding
	err := d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		var err error
		finding, err = RecordFindingTx(ctx, tx, in, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, accountDeleted := range []bool{false, true} {
		if accountDeleted {
			if _, err := d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, credential.ID); err != nil {
				t.Fatal(err)
			}
		}
		if blocked, err := d.FindingPlanProvenanceBlocked(ctx, finding.FindingID); err != nil || !blocked {
			t.Fatalf("blocked=%v err=%v", blocked, err)
		}
		if err := d.SetFindingVerification(finding.FindingID, VerificationVerified, 3, "matching quote"); err == nil || !strings.Contains(err.Error(), PlanProvenanceBlockedReason) {
			t.Fatalf("verified incomplete lineage: %v", err)
		}
		// Cover SQL writers such as retests and imports, not only the API helper.
		if _, err := d.Exec(`UPDATE findings SET verification_status='verified' WHERE id=$1`, finding.FindingID); err == nil {
			t.Fatal("direct SQL bypassed provenance gate")
		}
		if err := d.SetFindingVerification(finding.FindingID, VerificationBlocked, 0, PlanProvenanceBlockedReason); err != nil {
			t.Fatal(err)
		}
		check, err := store.VerifyFindingProofForNode(ctx, finding.NodeID, func(context.Context, string) (bool, error) {
			t.Fatal("incomplete lineage reached capture checker")
			return true, nil
		})
		if err != nil || check.Proven || check.Reason != PlanProvenanceBlockedReason {
			t.Fatalf("proof=%+v err=%v", check, err)
		}
	}
	other, err := d.CreateTaskWithOptions("other task", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DeleteFindingsByTask(other.ID); d.DeleteTask(other.ID) })
	check, err := d.Exploration(other.ExplorationID).VerifyFindingProofForNode(ctx, finding.NodeID, nil)
	if err != nil || check.Proven || check.FindingID != 0 {
		t.Fatalf("cross-task finding exposed: %+v %v", check, err)
	}
	ordinary, err := d.AddFinding(other.ID, 0, "ordinary", "", SeverityLow, "synthetic", "", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetFindingVerification(ordinary, VerificationVerified, 3, "ordinary provider regression"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_finding_holds SET original_task_id=$1 WHERE finding_id=$2`, other.ID, finding.FindingID); err == nil {
		t.Fatal("finding hold was mutable")
	}
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_finding_holds WHERE finding_id=$1`, finding.FindingID); err == nil {
		t.Fatal("finding hold was deletable while its finding exists")
	}
	// A reproduced retest must finish normally without promoting the finding.
	retest := runRetest(t, d, finding.FindingID, "reproduced", "synthetic reproduction", "completed")
	var retestStatus string
	if err := d.QueryRow(`SELECT status FROM finding_retests WHERE id=$1`, retest).Scan(&retestStatus); err != nil || retestStatus != "completed" {
		t.Fatalf("guarded retest did not finish: %q %v", retestStatus, err)
	}
	if status, _, _ := verificationOf(t, d, finding.FindingID); status == VerificationVerified {
		t.Fatal("retest verified incomplete lineage")
	}
	// DeleteTask retains standalone findings. It must not remove their guard.
	if err := d.DeleteTask(task.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id=$1`, finding.FindingID) })
	if blocked, err := d.FindingPlanProvenanceBlocked(ctx, finding.FindingID); err != nil || !blocked {
		t.Fatalf("deleted task lost hold: %v %v", blocked, err)
	}
	if err := d.SetFindingVerification(finding.FindingID, VerificationVerified, 3, "orphaned evidence"); err == nil {
		t.Fatal("deleted task bypassed provenance gate")
	}
}

func TestPlanBindingHoldsExistingFindings(t *testing.T) {
	d, _, _, originalRun, _ := planActionFixture(t)
	ctx := t.Context()
	var profileID int64
	if err := d.QueryRow(`SELECT profile_id FROM chatgpt_plan_run_authorizations WHERE run_id=$1`, originalRun).Scan(&profileID); err != nil {
		t.Fatal(err)
	}
	task, err := d.CreateTaskWithOptions("existing observations", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DeleteFindingsByTask(task.ID); d.DeleteTask(task.ID) })
	finding, err := d.AddFinding(task.ID, 0, "existing", "", SeverityLow, "synthetic", "", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	run := uuid.New()
	if err := d.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 1, profileID, true, ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	var originalTask int64
	if err := d.QueryRow(`SELECT original_task_id FROM chatgpt_plan_finding_holds WHERE finding_id=$1`, finding).Scan(&originalTask); err != nil || originalTask != task.ID {
		t.Fatalf("existing finding lost classification: %d %v", originalTask, err)
	}
	if err := d.SetFindingVerification(finding, VerificationVerified, 3, "preexisting capture"); err == nil {
		t.Fatal("existing finding bypassed provenance gate")
	}
}

// A task can become guarded after a finding was stored, through a classifier
// without its own hold trigger. The hold must still be written before the
// classification disappears (task deletion) or the finding is reassigned.
func TestPlanLateGuardHoldsFindingsOnDeleteAndReassign(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTaskWithOptions("late guard", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DeleteTask(task.ID) })
	other, err := d.CreateTaskWithOptions("late guard other", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DeleteFindingsByTask(other.ID); d.DeleteTask(other.ID) })
	var findings [2]int64
	for i := range findings {
		id, err := d.AddFinding(task.ID, 0, "late", "", SeverityLow, "synthetic", "", "fixture", nil)
		if err != nil {
			t.Fatal(err)
		}
		findings[i] = id
		t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id=$1`, id) })
	}
	intent, err := d.Exploration(task.ExplorationID).AddIntent(map[string]any{"summary": "synthetic GET"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO chatgpt_plan_sandbox_dispatches(task_id,intent_id) VALUES($1,$2)`, task.ID, intent); err != nil {
		t.Fatal(err)
	}
	holds := func(id int64) (n int, original int64) {
		t.Helper()
		if err := d.QueryRow(`SELECT count(*),COALESCE(max(original_task_id),0) FROM chatgpt_plan_finding_holds WHERE finding_id=$1`, id).Scan(&n, &original); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, id := range findings {
		if n, _ := holds(id); n != 0 {
			t.Fatalf("fixture precondition: finding %d already held", id)
		}
	}
	if _, err := d.Exec(`UPDATE findings SET task_id=$1 WHERE id=$2`, other.ID, findings[0]); err != nil {
		t.Fatal(err)
	}
	if n, original := holds(findings[0]); n != 1 || original != task.ID {
		t.Fatalf("reassigned finding hold=%d original=%d", n, original)
	}
	if err := d.DeleteTask(task.ID); err != nil {
		t.Fatal(err)
	}
	if n, original := holds(findings[1]); n != 1 || original != task.ID {
		t.Fatalf("deleted-task finding hold=%d original=%d", n, original)
	}
	for _, id := range findings {
		if err := d.SetFindingVerification(id, VerificationVerified, 3, "laundered"); err == nil || !strings.Contains(err.Error(), PlanProvenanceBlockedReason) {
			t.Fatalf("finding %d escaped gate: %v", id, err)
		}
	}
}
