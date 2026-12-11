package db

import (
	"context"
	"database/sql"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
)

// IsChatGPTPlanTask preserves the guard even after credentials are deleted.
func (d *DB) IsChatGPTPlanTask(ctx context.Context, taskID int64) (bool, error) {
	var guarded bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_task_identity WHERE task_id=$1) OR EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations WHERE task_id=$1) OR EXISTS(SELECT 1 FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1)`, taskID).Scan(&guarded)
	return guarded, err
}

// BindChatGPTPlanRunnerAdmission snapshots task, consent and owner from database
// records, never model arguments. The runner-generated ID is persisted before
// start. A failure leaves a reserved runner operation and the original hold.
func (d *DB) BindChatGPTPlanRunnerAdmission(ctx context.Context, taskID, intentID int64, executionID, digest string, sessionVersion int64) error {
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil || len(digest) != 64 || strings.ToLower(digest) != digest {
		return ErrChatGPTPlanActionReconciliation
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return ErrChatGPTPlanActionReconciliation
	}
	return bindPlanRunnerAdmission(ctx, d, taskID, intentID, id, digest, sessionVersion)
}

// planExecer is satisfied by *DB and *sql.Tx.
type planExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func bindPlanRunnerAdmission(ctx context.Context, q planExecer, taskID, intentID int64, id uuid.UUID, digest string, sessionVersion int64) error {
	res, err := q.ExecContext(ctx, `INSERT INTO chatgpt_plan_runner_admissions(task_id,intent_id,execution_id,request_digest,run_id,actor_subject,account_id,profile_id,model)
 SELECT j.task_id,j.intent_id,$3,$4,a.run_id,a.actor_subject,a.account_id,a.profile_id,a.model
 FROM chatgpt_plan_sandbox_dispatches j
 JOIN tasks t ON t.id=j.task_id
 JOIN exploration_nodes n ON n.id=j.intent_id AND n.exploration_id=t.exploration_id
 JOIN chatgpt_plan_run_authorizations a ON a.task_id=j.task_id
 JOIN chatgpt_plan_task_identity identity ON identity.task_id=a.task_id AND identity.run_id=a.run_id
 AND identity.actor_subject=a.actor_subject AND identity.account_id=a.account_id AND identity.profile_id=a.profile_id AND identity.model=a.model
 JOIN chatgpt_plan_credentials c ON c.id=a.account_id
 JOIN chatgpt_plan_model_profiles p ON p.id=a.profile_id
 WHERE j.task_id=$1 AND j.intent_id=$2 AND n.kind='intent' AND n.state='running'
 AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=j.task_id)
 AND a.session_version=$5 AND a.revoked_at IS NULL AND a.expires_at>now() AND a.authorization_scope='synthetic_local_fixture'
 AND c.owner_subject=a.actor_subject AND c.token_type='Bearer' AND c.expires_at>now()
 AND c.access_token<>'' AND c.refresh_token<>''
 AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' ')) AND 'resource.invoke'=ANY(string_to_array(c.scopes,' '))
 AND p.account_id=a.account_id AND p.model=a.model AND p.credential_type='chatgpt_plan_oauth'
 ON CONFLICT DO NOTHING`, taskID, intentID, id, digest, sessionVersion)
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
	return nil
}

func (d *DB) ChatGPTPlanRunnerAdmission(ctx context.Context, taskID, intentID int64) (string, error) {
	var id string
	err := d.QueryRowContext(ctx, `SELECT execution_id FROM chatgpt_plan_runner_admissions WHERE task_id=$1 AND intent_id=$2`, taskID, intentID).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}
