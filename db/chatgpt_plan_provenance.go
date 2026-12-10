package db

import "context"

// PlanProvenanceBlockedReason is returned while the execution lineage of a
// guarded finding cannot be established. Runner receipts, task-owned captures,
// operator assessments, account deletion and timestamps never open the gate;
// only the verifier from migration 0038 does, and only for a finding whose
// every evidence binding resolves to one consistent execution lineage.
const PlanProvenanceBlockedReason = "guarded Plan execution provenance is incomplete; verification blocked"

func (d *DB) FindingPlanProvenanceBlocked(ctx context.Context, findingID int64) (bool, error) {
	var blocked bool
	err := d.QueryRowContext(ctx, `SELECT (chatgpt_plan_task_is_guarded(task_id)
 OR EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds WHERE finding_id=$1))
 AND NOT chatgpt_plan_finding_lineage_complete($1)
 FROM findings WHERE id=$1`, findingID).Scan(&blocked)
	return blocked, err
}
