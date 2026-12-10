package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

var ErrChatGPTPlanAssessmentConflict = errors.New("action already assessed or unavailable")

// HoldRecoveredChatGPTPlanTask is called before restoring any task runtime.
// A pending approval is preserved; its lost continuation is never recreated.
func (d *DB) HoldRecoveredChatGPTPlanTask(ctx context.Context, taskID int64) error {
	_, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_recovery_holds(task_id)
 SELECT t.id FROM tasks t WHERE t.id=$1 AND t.status NOT IN ('done','failed','timeout')
 AND EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations a WHERE a.task_id=t.id)
 ON CONFLICT DO NOTHING`, taskID)
	return err
}

type ChatGPTPlanActionAssessment struct {
	Actor          string    `json:"actor"`
	SessionVersion int64     `json:"session_version"`
	Outcome        string    `json:"outcome"`
	Justification  string    `json:"justification"`
	DecidedAt      time.Time `json:"decided_at"`
}

type ChatGPTPlanActionReview struct {
	TaskID            int64                        `json:"task_id"`
	IntentID          int64                        `json:"intent_id"`
	FirstDispatchedAt time.Time                    `json:"first_dispatched_at"`
	ExecutionState    string                       `json:"execution_state"`
	RetryAllowed      bool                         `json:"retry_allowed"`
	Assessment        *ChatGPTPlanActionAssessment `json:"assessment"`
}

// Review access is account-owner scoped, including after consent revocation.
// Revocation must stop execution without preventing investigation of its effects.
func (d *DB) ChatGPTPlanActionReviews(ctx context.Context, taskID int64, actor string) ([]ChatGPTPlanActionReview, error) {
	var owned bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations a
 JOIN chatgpt_plan_credentials c ON c.id=a.account_id
 WHERE a.task_id=$1 AND a.actor_subject=$2 AND c.owner_subject=$2)`, taskID, actor).Scan(&owned)
	if err != nil {
		return nil, err
	}
	if actor == "" || !owned {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	rows, err := d.QueryContext(ctx, `SELECT j.task_id,j.intent_id,j.first_dispatched_at,
 r.actor_subject,r.session_version,r.outcome,r.justification,r.decided_at
 FROM chatgpt_plan_sandbox_dispatches j LEFT JOIN chatgpt_plan_action_assessments r USING(task_id,intent_id)
 WHERE j.task_id=$1 ORDER BY j.first_dispatched_at,j.intent_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanActionReview{}
	for rows.Next() {
		var v ChatGPTPlanActionReview
		var actor, outcome, why sql.NullString
		var version sql.NullInt64
		var at sql.NullTime
		if err := rows.Scan(&v.TaskID, &v.IntentID, &v.FirstDispatchedAt, &actor, &version, &outcome, &why, &at); err != nil {
			return nil, err
		}
		v.ExecutionState = "uncertain"
		if actor.Valid {
			v.Assessment = &ChatGPTPlanActionAssessment{actor.String, version.Int64, outcome.String, why.String, at.Time}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AssessChatGPTPlanAction records a human assertion, not a verified runner result.
// It intentionally cannot clear a hold, change an approval or enqueue execution.
func (d *DB) AssessChatGPTPlanAction(ctx context.Context, taskID, intentID int64, actor string, version int64, outcome, why string) error {
	why = strings.TrimSpace(why)
	if taskID <= 0 || intentID <= 0 || actor == "" || version < 0 || len(why) == 0 || len(why) > 4096 {
		return ErrChatGPTPlanRunUnauthorized
	}
	switch outcome {
	case "confirmed_completed", "confirmed_not_executed", "uncertain":
	default:
		return ErrChatGPTPlanRunUnauthorized
	}
	res, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_action_assessments(task_id,intent_id,actor_subject,session_version,outcome,justification)
 SELECT j.task_id,j.intent_id,$3,$4,$5,$6 FROM chatgpt_plan_sandbox_dispatches j
 WHERE j.task_id=$1 AND j.intent_id=$2 AND EXISTS (
 SELECT 1 FROM chatgpt_plan_run_authorizations a JOIN chatgpt_plan_credentials c ON c.id=a.account_id
 WHERE a.task_id=j.task_id AND a.actor_subject=$3 AND c.owner_subject=$3)
 ON CONFLICT DO NOTHING`, taskID, intentID, actor, version, outcome, why)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrChatGPTPlanAssessmentConflict
	}
	return nil
}
