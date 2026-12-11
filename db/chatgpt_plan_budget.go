package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// DefaultChatGPTPlanModelRequests is the budget of a guarded task that was
// created without one. A task is never unmetered.
const DefaultChatGPTPlanModelRequests = 300

// ErrChatGPTPlanBudgetExhausted is returned when a guarded task has used all
// the model requests it was allowed.
var ErrChatGPTPlanBudgetExhausted = errors.New("the guarded task has used its model request budget")

// ChatGPTPlanModelUsage is what a guarded task has asked of the model.
type ChatGPTPlanModelUsage struct {
	Requests     int   `json:"requests"`
	Limit        int   `json:"limit"`
	Extensions   int   `json:"extensions"`
	Failed       int   `json:"failed"`
	Unfinished   int   `json:"unfinished"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	Exhausted    bool  `json:"exhausted"`
}

// SetChatGPTPlanModelBudget records the budget a task is created with. It can
// be set once.
func (d *DB) SetChatGPTPlanModelBudget(ctx context.Context, taskID int64, maxRequests int, actor string) error {
	if taskID <= 0 || maxRequests < 1 || maxRequests > 100000 || actor == "" {
		return errors.New("invalid model request budget")
	}
	_, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_model_budgets(task_id,max_requests,set_by) VALUES($1,$2,$3)`, taskID, maxRequests, actor)
	return err
}

type planBudgetQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func planModelUsage(ctx context.Context, q planBudgetQuerier, taskID int64) (ChatGPTPlanModelUsage, error) {
	var u ChatGPTPlanModelUsage
	err := q.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT max_requests FROM chatgpt_plan_model_budgets WHERE task_id=$1),$2)
  + COALESCE((SELECT sum(added_requests) FROM chatgpt_plan_model_budget_extensions WHERE task_id=$1),0),
 (SELECT count(*) FROM chatgpt_plan_model_budget_extensions WHERE task_id=$1),
 count(*), count(*) FILTER (WHERE state='failed'), count(*) FILTER (WHERE state='sent'),
 COALESCE(sum(input_tokens),0), COALESCE(sum(output_tokens),0)
 FROM chatgpt_plan_model_requests WHERE task_id=$1`, taskID, DefaultChatGPTPlanModelRequests).
		Scan(&u.Limit, &u.Extensions, &u.Requests, &u.Failed, &u.Unfinished, &u.InputTokens, &u.OutputTokens)
	u.Exhausted = u.Requests >= u.Limit
	return u, err
}

// ChatGPTPlanModelUsageOf reports a task's model usage and budget.
func (d *DB) ChatGPTPlanModelUsageOf(ctx context.Context, taskID int64) (ChatGPTPlanModelUsage, error) {
	return planModelUsage(ctx, d, taskID)
}

// ReserveChatGPTPlanModelRequest counts one model request of a guarded task
// before it is sent. It returns ErrChatGPTPlanBudgetExhausted, and records
// nothing, when the budget is used. Reservations of one task are serialized,
// so concurrent conversations cannot pass the limit together.
func (d *DB) ReserveChatGPTPlanModelRequest(ctx context.Context, taskID int64, session string, instance uuid.UUID) (int64, ChatGPTPlanModelUsage, error) {
	var usage ChatGPTPlanModelUsage
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, usage, err
	}
	defer tx.Rollback() //nolint:errcheck
	var guarded bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_task_identity WHERE task_id=$1)`, taskID).Scan(&guarded); err != nil {
		return 0, usage, err
	}
	if !guarded {
		return 0, usage, errors.New("not a guarded ChatGPT Plan task")
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chatgpt_plan_model_budget:'||($1::bigint)::text, 0))`, taskID); err != nil {
		return 0, usage, err
	}
	if usage, err = planModelUsage(ctx, tx, taskID); err != nil {
		return 0, usage, err
	}
	if usage.Exhausted {
		return 0, usage, ErrChatGPTPlanBudgetExhausted
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_model_requests(task_id,session_id,instance) VALUES($1,$2,$3) RETURNING id`, taskID, session, instance).Scan(&id); err != nil {
		return 0, usage, err
	}
	if err := tx.Commit(); err != nil {
		return 0, usage, err
	}
	usage.Requests++
	usage.Unfinished++
	usage.Exhausted = usage.Requests >= usage.Limit
	return id, usage, nil
}

// FinishChatGPTPlanModelRequest records how a reserved request ended and the
// usage the provider reported for it.
func (d *DB) FinishChatGPTPlanModelRequest(ctx context.Context, id int64, failed bool, inputTokens, outputTokens int64) error {
	state := "completed"
	if failed {
		state = "failed"
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_model_requests SET state=$2,input_tokens=$3,output_tokens=$4,finished_at=now() WHERE id=$1 AND state='sent'`, id, state, inputTokens, outputTokens)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("model request %d was not open", id)
	}
	return nil
}

// ExtendChatGPTPlanModelBudget records the owner's decision to allow a held
// task more model requests. It changes nothing else: not the hold, not the
// consent, not any call.
func (d *DB) ExtendChatGPTPlanModelBudget(ctx context.Context, taskID int64, actor string, sessionVersion int64, consent bool, addRequests int, justification string) (ChatGPTPlanModelUsage, error) {
	var usage ChatGPTPlanModelUsage
	justification = strings.TrimSpace(justification)
	if !consent || addRequests < 1 || addRequests > 1000 || justification == "" || len(justification) > 2000 {
		return usage, errors.New("explicit consent, 1 to 1000 added requests and a justification are required")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return usage, err
	}
	defer tx.Rollback() //nolint:errcheck
	var owner string
	var current, revoked bool
	err = tx.QueryRowContext(ctx, `SELECT i.actor_subject, a.expires_at>now() AND a.session_version=$2, a.revoked_at IS NOT NULL
 FROM chatgpt_plan_task_identity i JOIN chatgpt_plan_run_authorizations a ON a.task_id=i.task_id AND a.run_id=i.run_id AND a.actor_subject=i.actor_subject
 WHERE i.task_id=$1 FOR UPDATE OF a`, taskID, sessionVersion).Scan(&owner, &current, &revoked)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != actor) {
		return usage, ErrChatGPTPlanRunUnauthorized
	}
	if err != nil {
		return usage, err
	}
	if revoked || !current {
		return usage, errors.New("the task's consent is not current; renew it before extending the budget")
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chatgpt_plan_model_budget:'||($1::bigint)::text, 0))`, taskID); err != nil {
		return usage, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_model_budget_extensions(task_id,actor_subject,session_version,added_requests,justification) VALUES($1,$2,$3,$4,$5)`,
		taskID, actor, sessionVersion, addRequests, justification); err != nil {
		return usage, err
	}
	if usage, err = planModelUsage(ctx, tx, taskID); err != nil {
		return usage, err
	}
	return usage, tx.Commit()
}
