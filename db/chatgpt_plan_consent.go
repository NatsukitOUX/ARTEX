package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ChatGPTPlanConsentRenewal is one recorded renewal of a guarded task's consent.
type ChatGPTPlanConsentRenewal struct {
	ID                     int64     `json:"id"`
	TaskID                 int64     `json:"task_id"`
	RunID                  uuid.UUID `json:"run_id"`
	Actor                  string    `json:"actor_subject"`
	PreviousSessionVersion int64     `json:"previous_session_version"`
	SessionVersion         int64     `json:"session_version"`
	PreviousExpiresAt      time.Time `json:"previous_expires_at"`
	ExpiresAt              time.Time `json:"expires_at"`
	Justification          string    `json:"justification"`
	RenewedAt              time.Time `json:"renewed_at"`
}

// RenewChatGPTPlanTaskConsent records a fresh consent of the task's owner for
// a task that already has one. Only the expiry and the login-session version of
// the authorization move; the run id, task binding, actor, account, profile,
// model and scope stay as they are, so nothing the task owns changes hands. It
// refuses, as unauthorized, a revoked authorization, another actor, a task
// identity that no longer matches the authorization, and a credential or
// profile that would not pass the ordinary consent check. Ownership of the
// task by a panel process is not touched: a renewal neither claims nor
// releases it.
func (d *DB) RenewChatGPTPlanTaskConsent(ctx context.Context, taskID int64, actor string, sessionVersion int64, consent bool, justification string, expiresAt time.Time) (*ChatGPTPlanConsentRenewal, error) {
	justification = strings.TrimSpace(justification)
	now := time.Now()
	if taskID <= 0 || actor == "" || sessionVersion < 0 || !consent || justification == "" || len(justification) > 4096 ||
		!expiresAt.After(now) || expiresAt.After(now.Add(24*time.Hour)) {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r := ChatGPTPlanConsentRenewal{TaskID: taskID, Actor: actor, SessionVersion: sessionVersion, Justification: justification}
	err = tx.QueryRowContext(ctx, `SELECT a.run_id, a.session_version, a.expires_at FROM chatgpt_plan_run_authorizations a
 JOIN chatgpt_plan_task_identity i ON i.task_id=a.task_id AND i.run_id=a.run_id AND i.actor_subject=a.actor_subject
   AND i.account_id=a.account_id AND i.profile_id=a.profile_id AND i.model=a.model
 JOIN chatgpt_plan_credentials c ON c.id=a.account_id
 JOIN chatgpt_plan_model_profiles p ON p.id=a.profile_id
 WHERE a.task_id=$1 AND a.actor_subject=$2 AND a.revoked_at IS NULL
   AND a.authorization_scope='synthetic_local_fixture' AND c.owner_subject=a.actor_subject
   AND p.account_id=a.account_id AND p.model=a.model
   AND p.credential_type='chatgpt_plan_oauth' AND c.token_type='Bearer'
   AND c.expires_at>now() AND c.access_token<>'' AND c.refresh_token<>''
   AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' '))
   AND 'resource.invoke'=ANY(string_to_array(c.scopes,' '))
 FOR UPDATE OF a`, taskID, actor).Scan(&r.RunID, &r.PreviousSessionVersion, &r.PreviousExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	if err != nil {
		return nil, err
	}
	// The stored expiry is the database's, so "longer than before" is decided there.
	err = tx.QueryRowContext(ctx, `UPDATE chatgpt_plan_run_authorizations SET expires_at=$3, session_version=$4
 WHERE run_id=$1 AND task_id=$2 AND revoked_at IS NULL AND $3>now() AND ($3>expires_at OR session_version<>$4)
 RETURNING expires_at`, r.RunID, taskID, expiresAt, sessionVersion).Scan(&r.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_consent_renewals(task_id,run_id,actor_subject,previous_session_version,session_version,previous_expires_at,expires_at,justification)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id, renewed_at`, taskID, r.RunID, actor, r.PreviousSessionVersion, sessionVersion, r.PreviousExpiresAt, r.ExpiresAt, justification).Scan(&r.ID, &r.RenewedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &r, nil
}

// ChatGPTPlanConsentRenewals lists a task's consent renewals, oldest first.
func (d *DB) ChatGPTPlanConsentRenewals(ctx context.Context, taskID int64) ([]ChatGPTPlanConsentRenewal, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,task_id,run_id,actor_subject,previous_session_version,session_version,previous_expires_at,expires_at,justification,renewed_at
 FROM chatgpt_plan_consent_renewals WHERE task_id=$1 ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanConsentRenewal{}
	for rows.Next() {
		var r ChatGPTPlanConsentRenewal
		if err := rows.Scan(&r.ID, &r.TaskID, &r.RunID, &r.Actor, &r.PreviousSessionVersion, &r.SessionVersion, &r.PreviousExpiresAt, &r.ExpiresAt, &r.Justification, &r.RenewedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ChatGPTPlanConsentState describes the consent of a guarded task as its owner
// sees it. State is current, expired, revoked or other_session.
type ChatGPTPlanConsentState struct {
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ChatGPTPlanTaskConsent reports the state of the task's consent for its owner
// and login session. It decides nothing: every boundary still resolves the
// authorization itself.
func (d *DB) ChatGPTPlanTaskConsent(ctx context.Context, taskID int64, actor string, sessionVersion int64) (ChatGPTPlanConsentState, error) {
	var out ChatGPTPlanConsentState
	var revoked, expired bool
	var version int64
	err := d.QueryRowContext(ctx, `SELECT a.revoked_at IS NOT NULL, a.expires_at<=now(), a.session_version, a.expires_at
 FROM chatgpt_plan_run_authorizations a JOIN chatgpt_plan_task_identity i ON i.task_id=a.task_id AND i.run_id=a.run_id
 WHERE a.task_id=$1 AND i.actor_subject=$2 AND a.actor_subject=$2`, taskID, actor).Scan(&revoked, &expired, &version, &out.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrChatGPTPlanRunUnauthorized
	}
	if err != nil {
		return out, err
	}
	switch {
	case revoked:
		out.State = "revoked"
	case version != sessionVersion:
		out.State = "other_session"
	case expired:
		out.State = "expired"
	default:
		out.State = "current"
	}
	return out, nil
}
