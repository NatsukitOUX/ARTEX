package db

import "context"

// PlanProvenanceBlockedReason is deliberately a closed gate, not a claim that
// runner IDs or task-owned captures establish execution-specific provenance.
// Replace it only with a verifier of the complete immutable chain. Account
// deletion, operator assessments and runner completion cannot open this gate.
const PlanProvenanceBlockedReason = "guarded Plan execution provenance is incomplete; verification blocked"

func (d *DB) FindingPlanProvenanceBlocked(ctx context.Context, findingID int64) (bool, error) {
	var blocked bool
	err := d.QueryRowContext(ctx, `SELECT chatgpt_plan_task_is_guarded(task_id)
 OR EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds WHERE finding_id=$1)
 FROM findings WHERE id=$1`, findingID).Scan(&blocked)
	return blocked, err
}
