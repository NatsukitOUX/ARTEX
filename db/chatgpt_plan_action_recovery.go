package db

import (
	"context"
	"errors"
)

var ErrChatGPTPlanActionReconciliation = errors.New("guarded plan sandbox action requires operator reconciliation before execution")

// MarkChatGPTPlanSandboxDispatch persists uncertainty before a runner call is
// sent. Ordinary providers have no bound Plan authorization and are unchanged.
// A task-bound Plan call without a live, task-owned intent fails closed.
func (d *DB) MarkChatGPTPlanSandboxDispatch(ctx context.Context, taskID, runTaskID, explorationID, intentID int64) error {
	// Without a stored tool call the row is written once and never accepted
	// again; see MarkChatGPTPlanSandboxDispatchForCall for the statement.
	_, err := d.MarkChatGPTPlanSandboxDispatchForCall(ctx, taskID, runTaskID, explorationID, intentID, "", "")
	return err
}

// HasUnreconciledChatGPTPlanAction holds a nonterminal task after ANY guarded
// sandbox dispatch, or a persisted recovery hold before the first dispatch.
// Even a done intent does not prove that a later planner intent will avoid
// repeating its external side effect after a process restart.
func (d *DB) HasUnreconciledChatGPTPlanAction(ctx context.Context, taskID int64) (bool, error) {
	var pending bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM chatgpt_plan_sandbox_dispatches a
JOIN tasks t ON t.id=a.task_id
WHERE a.task_id=$1 AND t.status NOT IN ('done','failed','timeout')) OR EXISTS (SELECT 1 FROM chatgpt_plan_recovery_holds h JOIN tasks t ON t.id=h.task_id WHERE h.task_id=$1 AND t.status NOT IN ('done','failed','timeout'))`, taskID).Scan(&pending)
	return pending, err
}
