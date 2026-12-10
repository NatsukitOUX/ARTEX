package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Only this synthetic, local authorization scope is implemented. No task
// selector or production target can consume a guarded run authorization.
const ChatGPTPlanSyntheticScope = "synthetic_local_fixture"

var ErrChatGPTPlanRunUnauthorized = errors.New("ChatGPT plan run is not authorized")

type ChatGPTPlanRunAuthorization struct {
	RunID          uuid.UUID
	ActorSubject   string
	SessionVersion int64
	AccountID      int64
	ProfileID      int64
	Model          string
	Scope          string
	ConsentedAt    time.Time
	ExpiresAt      time.Time
	TaskID         sql.NullInt64
}

// BindChatGPTPlanRunToTask binds a fresh local consent to exactly one task.
// Rebinding, a missing task, a revoked/expired consent, and an actor/session
// mismatch fail closed. Task-engine fixtures must resolve through this binding.
func (d *DB) BindChatGPTPlanRunToTask(ctx context.Context, runID uuid.UUID, taskID int64, actor string, sessionVersion int64) error {
	if runID == uuid.Nil || taskID <= 0 || actor == "" {
		return ErrChatGPTPlanRunUnauthorized
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_run_authorizations a SET task_id=$2
		WHERE a.run_id=$1 AND a.task_id IS NULL AND a.actor_subject=$3 AND a.session_version=$4
		  AND a.revoked_at IS NULL AND a.expires_at>now() AND a.authorization_scope='synthetic_local_fixture'
		  AND EXISTS (SELECT 1 FROM tasks t WHERE t.id=$2)
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_task_identity WHERE task_id=$2)`, runID, taskID, actor, sessionVersion)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrChatGPTPlanRunUnauthorized
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_task_identity(task_id,run_id,actor_subject,account_id,profile_id,model,consented_at)
 SELECT task_id,run_id,actor_subject,account_id,profile_id,model,consented_at FROM chatgpt_plan_run_authorizations WHERE run_id=$1`, runID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ResolveChatGPTPlanTaskRun rechecks the exact task binding on every request.
// The ordinary run resolver still enforces account ownership, entitlement,
// profile/model pinning, session version, expiry and revocation.
func (d *DB) ResolveChatGPTPlanTaskRun(ctx context.Context, runID uuid.UUID, taskID int64, actor string, sessionVersion int64) (*ChatGPTPlanRunAuthorization, error) {
	if taskID <= 0 {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	a, err := d.ResolveChatGPTPlanRun(ctx, runID, actor, sessionVersion)
	if err != nil {
		return nil, err
	}
	var identityMatches bool
	if err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_task_identity
 WHERE task_id=$1 AND run_id=$2 AND actor_subject=$3 AND account_id=$4 AND profile_id=$5 AND model=$6)`, taskID, runID, actor, a.AccountID, a.ProfileID, a.Model).Scan(&identityMatches); err != nil {
		return nil, err
	}
	if !identityMatches || !a.TaskID.Valid || a.TaskID.Int64 != taskID {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	return a, nil
}

// AuthorizeChatGPTPlanRun records a fresh, explicit consent decision. The
// profile, account owner, and granted subscription scope are checked in the
// same statement as the insert. Reusing an ID cannot renew old consent.
func (d *DB) AuthorizeChatGPTPlanRun(ctx context.Context, runID uuid.UUID, actor string, sessionVersion, profileID int64, consent bool, scope string, expiresAt time.Time) error {
	if runID == uuid.Nil || actor == "" || sessionVersion < 0 || profileID <= 0 || !consent || scope != ChatGPTPlanSyntheticScope || !expiresAt.After(time.Now()) || expiresAt.After(time.Now().Add(24*time.Hour)) {
		return ErrChatGPTPlanRunUnauthorized
	}
	var inserted uuid.UUID
	err := d.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_run_authorizations(run_id,actor_subject,session_version,account_id,profile_id,model,authorization_scope,expires_at)
		SELECT $1,$2,$3,p.account_id,p.id,p.model,$4,$5
		FROM chatgpt_plan_model_profiles p JOIN chatgpt_plan_credentials c ON c.id=p.account_id
		WHERE p.id=$6 AND p.credential_type='chatgpt_plan_oauth' AND c.owner_subject=$2
		  AND c.token_type='Bearer' AND c.access_token<>'' AND c.refresh_token<>''
		  AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' '))
		  AND 'resource.invoke'=ANY(string_to_array(c.scopes,' '))
		RETURNING run_id`, runID, actor, sessionVersion, scope, expiresAt, profileID).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrChatGPTPlanRunUnauthorized
	}
	return err
}

// ResolveChatGPTPlanRun is called before every model request and token
// resolution. Revocation, profile edits, account changes, and session-version
// changes fail closed. It never selects token columns.
func (d *DB) ResolveChatGPTPlanRun(ctx context.Context, runID uuid.UUID, actor string, sessionVersion int64) (*ChatGPTPlanRunAuthorization, error) {
	if runID == uuid.Nil || actor == "" {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	var a ChatGPTPlanRunAuthorization
	err := d.QueryRowContext(ctx, `SELECT a.run_id,a.actor_subject,a.session_version,a.account_id,a.profile_id,a.model,a.authorization_scope,a.consented_at,a.expires_at,a.task_id
		FROM chatgpt_plan_run_authorizations a
		JOIN chatgpt_plan_model_profiles p ON p.id=a.profile_id
		JOIN chatgpt_plan_credentials c ON c.id=a.account_id
		WHERE a.run_id=$1 AND a.actor_subject=$2 AND a.session_version=$3
		  AND a.revoked_at IS NULL AND a.expires_at>now() AND a.authorization_scope='synthetic_local_fixture'
		  AND p.account_id=a.account_id AND p.model=a.model AND p.credential_type='chatgpt_plan_oauth'
		  AND c.owner_subject=a.actor_subject AND c.token_type='Bearer'
		  AND c.access_token<>'' AND c.refresh_token<>''
		  AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' '))
		  AND 'resource.invoke'=ANY(string_to_array(c.scopes,' '))`, runID, actor, sessionVersion).
		Scan(&a.RunID, &a.ActorSubject, &a.SessionVersion, &a.AccountID, &a.ProfileID, &a.Model, &a.Scope, &a.ConsentedAt, &a.ExpiresAt, &a.TaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (d *DB) RevokeChatGPTPlanRun(ctx context.Context, runID uuid.UUID, actor string, sessionVersion int64) error {
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE run_id=$1 AND actor_subject=$2 AND session_version=$3 AND revoked_at IS NULL`, runID, actor, sessionVersion)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrChatGPTPlanRunUnauthorized
	}
	return nil
}
