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
	var guarded bool
	if err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations WHERE task_id=$1)`, taskID).Scan(&guarded); err != nil {
		return err
	}
	if !guarded {
		return nil
	}
	if taskID <= 0 || runTaskID != taskID || explorationID <= 0 || intentID <= 0 {
		return ErrChatGPTPlanActionReconciliation
	}
	// Serialize every guarded dispatch on the task row. Without this lock two
	// concurrent intents could each observe no earlier marker and both dial.
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var ownedExploration int64
	if err := tx.QueryRowContext(ctx, `SELECT exploration_id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&ownedExploration); err != nil {
		return err
	}
	if ownedExploration != explorationID {
		return ErrChatGPTPlanActionReconciliation
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_sandbox_dispatches(task_id,intent_id)
SELECT t.id,n.id FROM tasks t JOIN exploration_nodes n ON n.exploration_id=t.exploration_id
WHERE t.id=$1 AND t.exploration_id=$2 AND n.id=$3 AND n.kind='intent' AND n.state='running'
  AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_recovery_holds WHERE task_id=t.id)
  AND EXISTS (SELECT 1 FROM chatgpt_plan_run_authorizations a
    JOIN chatgpt_plan_credentials c ON c.id=a.account_id
    JOIN chatgpt_plan_model_profiles p ON p.id=a.profile_id
    WHERE a.task_id=t.id AND a.revoked_at IS NULL AND a.expires_at>now()
    AND a.authorization_scope='synthetic_local_fixture' AND c.owner_subject=a.actor_subject
    AND p.account_id=a.account_id AND p.model=a.model
    AND p.credential_type='chatgpt_plan_oauth' AND c.token_type='Bearer'
    AND c.expires_at>now() AND c.access_token<>'' AND c.refresh_token<>''
    AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' '))
    AND 'resource.invoke'=ANY(string_to_array(c.scopes,' ')))
  AND NOT EXISTS (
    SELECT 1 FROM chatgpt_plan_sandbox_dispatches a
    JOIN exploration_nodes prior ON prior.id=a.intent_id
    WHERE a.task_id=t.id AND a.intent_id<>n.id AND prior.state<>'done'
  )
ON CONFLICT(task_id,intent_id) DO NOTHING`, taskID, explorationID, intentID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrChatGPTPlanActionReconciliation
	}
	return tx.Commit()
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
