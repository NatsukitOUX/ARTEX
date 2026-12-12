package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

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

// ChatGPTPlanRequestLimits are ceilings on live model requests beyond a
// task's own budget. They are ARTEX's limits, set by its operator, and say
// nothing about what the plan itself allows. Zero means no limit of that kind.
type ChatGPTPlanRequestLimits struct {
	// AccountPerDay is the most live requests one ChatGPT account may be
	// asked for in one UTC day, over all its tasks.
	AccountPerDay int `json:"account_per_day"`
	// SystemPerDay is the most live requests this database may record in one
	// UTC day, over all accounts.
	SystemPerDay int `json:"system_per_day"`
}

// ChatGPTPlanLimitError says which daily limit refused a request. Nothing was
// recorded and nothing was sent.
type ChatGPTPlanLimitError struct {
	// Scope is "account_day" or "system_day".
	Scope string
	Used  int
	Limit int
}

func (e *ChatGPTPlanLimitError) Error() string {
	what := "this ChatGPT account"
	if e.Scope == "system_day" {
		what = "this ARTEX installation"
	}
	return fmt.Sprintf("%s has used its daily live model request limit (%d of %d, UTC day)", what, e.Used, e.Limit)
}

// Routes of a guarded model request.
const (
	ChatGPTPlanRouteLive = "live"
	ChatGPTPlanRouteMock = "mock"
)

// ChatGPTPlanReservation describes one model request to be counted.
type ChatGPTPlanReservation struct {
	TaskID   int64
	Session  string
	Instance uuid.UUID
	// Route is ChatGPTPlanRouteLive for a request to the plan endpoint; the
	// daily limits apply to it. Empty means mock.
	Route string
	// Attempt is 1, or more for an automatic retry of the same request.
	Attempt int
	Limits  ChatGPTPlanRequestLimits
}

// planUsageDayLock serializes every live reservation of a database, so the
// daily counts are read and written by one transaction at a time, whichever
// panel process it belongs to.
const planUsageDayLock = `SELECT pg_advisory_xact_lock(hashtextextended('chatgpt_plan_usage_day', 0))`

// ReserveChatGPTPlanModelRequest counts one mock-route model request of a
// guarded task. See ReserveChatGPTPlanModelRequestWith.
func (d *DB) ReserveChatGPTPlanModelRequest(ctx context.Context, taskID int64, session string, instance uuid.UUID) (int64, ChatGPTPlanModelUsage, error) {
	return d.ReserveChatGPTPlanModelRequestWith(ctx, ChatGPTPlanReservation{TaskID: taskID, Session: session, Instance: instance})
}

// ReserveChatGPTPlanModelRequestWith counts one model request of a guarded
// task before it is sent: against the task's budget, and for a live request
// against the daily limits of its account and of the installation. It returns
// ErrChatGPTPlanBudgetExhausted or a *ChatGPTPlanLimitError, and records
// nothing, when a limit is used. The request row and its usage ledger row are
// written together. Reservations are serialized (per task, and all live ones
// together), so concurrent conversations, tasks or panel processes cannot
// pass a limit together.
func (d *DB) ReserveChatGPTPlanModelRequestWith(ctx context.Context, r ChatGPTPlanReservation) (int64, ChatGPTPlanModelUsage, error) {
	var usage ChatGPTPlanModelUsage
	route := r.Route
	if route == "" {
		route = ChatGPTPlanRouteMock
	}
	attempt := r.Attempt
	if attempt < 1 {
		attempt = 1
	}
	if (route != ChatGPTPlanRouteLive && route != ChatGPTPlanRouteMock) || attempt > 16 || r.Limits.AccountPerDay < 0 || r.Limits.SystemPerDay < 0 {
		return 0, usage, errors.New("invalid model request reservation")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, usage, err
	}
	defer tx.Rollback() //nolint:errcheck
	var accountID int64
	var actor, model string
	err = tx.QueryRowContext(ctx, `SELECT account_id, actor_subject, model FROM chatgpt_plan_task_identity WHERE task_id=$1`, r.TaskID).Scan(&accountID, &actor, &model)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, usage, errors.New("not a guarded ChatGPT Plan task")
	}
	if err != nil {
		return 0, usage, err
	}
	// Lock order: the day lock, then the task lock.
	if route == ChatGPTPlanRouteLive {
		if _, err := tx.ExecContext(ctx, planUsageDayLock); err != nil {
			return 0, usage, err
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chatgpt_plan_model_budget:'||($1::bigint)::text, 0))`, r.TaskID); err != nil {
		return 0, usage, err
	}
	if usage, err = planModelUsage(ctx, tx, r.TaskID); err != nil {
		return 0, usage, err
	}
	if usage.Exhausted {
		return 0, usage, ErrChatGPTPlanBudgetExhausted
	}
	limits := r.Limits
	if route == ChatGPTPlanRouteLive {
		// The database's ceiling binds every panel, whatever it was started
		// with; this panel's own lower number still applies.
		if limits, err = effectivePlanLimits(ctx, tx, r.Limits); err != nil {
			return 0, usage, err
		}
	}
	if route == ChatGPTPlanRouteLive && (limits.AccountPerDay > 0 || limits.SystemPerDay > 0) {
		var account, system int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE account_id=$1), count(*) FROM chatgpt_plan_usage_ledger
 WHERE route='live' AND usage_day=(now() AT TIME ZONE 'UTC')::date`, accountID).Scan(&account, &system); err != nil {
			return 0, usage, err
		}
		if limits.AccountPerDay > 0 && account >= limits.AccountPerDay {
			return 0, usage, &ChatGPTPlanLimitError{Scope: "account_day", Used: account, Limit: limits.AccountPerDay}
		}
		if limits.SystemPerDay > 0 && system >= limits.SystemPerDay {
			return 0, usage, &ChatGPTPlanLimitError{Scope: "system_day", Used: system, Limit: limits.SystemPerDay}
		}
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_model_requests(task_id,session_id,instance) VALUES($1,$2,$3) RETURNING id`, r.TaskID, r.Session, r.Instance).Scan(&id); err != nil {
		return 0, usage, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_usage_ledger(request_id,task_id,account_id,actor_subject,model,route,session_id,attempt,usage_day)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,(now() AT TIME ZONE 'UTC')::date)`, id, r.TaskID, accountID, actor, model, route, r.Session, attempt); err != nil {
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
	kind := ""
	if failed {
		kind = "unclassified"
	}
	return d.FinishChatGPTPlanModelRequestAs(ctx, id, kind, inputTokens, outputTokens)
}

var planFailureKind = regexp.MustCompile(`^[a-z_]{1,48}$`)

// FinishChatGPTPlanModelRequestAs is FinishChatGPTPlanModelRequest with the
// classification of the failure ("" for a completed request). The kind is a
// fixed label; anything else is stored as "unclassified". The request row and
// its ledger row are finished together.
func (d *DB) FinishChatGPTPlanModelRequestAs(ctx context.Context, id int64, failureKind string, inputTokens, outputTokens int64) error {
	state := "completed"
	if failureKind != "" {
		state = "failed"
		if !planFailureKind.MatchString(failureKind) {
			failureKind = "unclassified"
		}
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_model_requests SET state=$2,input_tokens=$3,output_tokens=$4,finished_at=now() WHERE id=$1 AND state='sent'`, id, state, inputTokens, outputTokens)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("model request %d was not open", id)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_usage_ledger SET state=$2,failure_kind=$3,input_tokens=$4,output_tokens=$5,finished_at=now() WHERE request_id=$1 AND state='sent'`,
		id, state, failureKind, inputTokens, outputTokens); err != nil {
		return err
	}
	return tx.Commit()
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

// planQuerier is a transaction or the database.
type planQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// effectivePlanLimits is the lower of a panel's configured daily limits and
// the database's ceiling, per limit. Zero in configured means "no number of
// this panel's own".
func effectivePlanLimits(ctx context.Context, q planQuerier, configured ChatGPTPlanRequestLimits) (ChatGPTPlanRequestLimits, error) {
	var account, system int
	err := q.QueryRowContext(ctx, `SELECT account_per_day, system_per_day FROM chatgpt_plan_usage_ceiling`).Scan(&account, &system)
	if errors.Is(err, sql.ErrNoRows) {
		return configured, nil
	}
	if err != nil {
		return configured, err
	}
	out := configured
	if out.AccountPerDay <= 0 || account < out.AccountPerDay {
		out.AccountPerDay = account
	}
	if out.SystemPerDay <= 0 || system < out.SystemPerDay {
		out.SystemPerDay = system
	}
	return out, nil
}

// ChatGPTPlanEffectiveLimits is what a live reservation of a panel with
// these configured limits is held to.
func (d *DB) ChatGPTPlanEffectiveLimits(ctx context.Context, configured ChatGPTPlanRequestLimits) (ChatGPTPlanRequestLimits, error) {
	return effectivePlanLimits(ctx, d, configured)
}

// DeclareChatGPTPlanLimits records a panel's daily limits in the database's
// ceiling and returns the ceiling that results. The first declaration sets
// it. A lower number lowers it. A higher number changes nothing unless raise
// is set, which is the operator's deliberate decision and replaces the
// ceiling with exactly these limits. Every change is in the history.
func (d *DB) DeclareChatGPTPlanLimits(ctx context.Context, limits ChatGPTPlanRequestLimits, instance uuid.UUID, raise bool) (ChatGPTPlanRequestLimits, error) {
	return d.DeclareChatGPTPlanLimitsFrom(ctx, limits, instance, raise, nil)
}

// ErrChatGPTPlanCeilingRaiseStale: a raise named stored limits that are no
// longer the stored ones. Nothing was raised.
var ErrChatGPTPlanCeilingRaiseStale = errors.New("the stored daily limits are not the ones the raise was written for")

// DeclareChatGPTPlanLimitsFrom is DeclareChatGPTPlanLimits with a raise that
// is bound to the ceiling it was decided against. With from set, the raise
// happens only if the stored ceiling is exactly *from. If the ceiling is
// already the requested one there is nothing to do. Otherwise (another panel
// changed it since, or the acknowledgement was left in place from an earlier
// raise) the ceiling is not raised: the declaration counts as an ordinary
// one, and ErrChatGPTPlanCeilingRaiseStale is returned with the ceiling in
// force.
func (d *DB) DeclareChatGPTPlanLimitsFrom(ctx context.Context, limits ChatGPTPlanRequestLimits, instance uuid.UUID, raise bool, from *ChatGPTPlanRequestLimits) (ChatGPTPlanRequestLimits, error) {
	if limits.AccountPerDay < 1 || limits.AccountPerDay > 100000 || limits.SystemPerDay < 1 || limits.SystemPerDay > 100000 {
		return ChatGPTPlanRequestLimits{}, errors.New("daily limits must be between 1 and 100000")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return ChatGPTPlanRequestLimits{}, err
	}
	defer tx.Rollback() //nolint:errcheck
	// The same lock as a reservation: a ceiling does not change under one.
	if _, err := tx.ExecContext(ctx, planUsageDayLock); err != nil {
		return ChatGPTPlanRequestLimits{}, err
	}
	var old ChatGPTPlanRequestLimits
	err = tx.QueryRowContext(ctx, `SELECT account_per_day, system_per_day FROM chatgpt_plan_usage_ceiling FOR UPDATE`).Scan(&old.AccountPerDay, &old.SystemPerDay)
	next, action := limits, "declared"
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_usage_ceiling(account_per_day, system_per_day) VALUES($1,$2)`, next.AccountPerDay, next.SystemPerDay); err != nil {
			return ChatGPTPlanRequestLimits{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_usage_ceiling_history(action,account_per_day,system_per_day,instance) VALUES('declared',$1,$2,$3)`,
			next.AccountPerDay, next.SystemPerDay, instance); err != nil {
			return ChatGPTPlanRequestLimits{}, err
		}
		return next, tx.Commit()
	case err != nil:
		return ChatGPTPlanRequestLimits{}, err
	}
	stale := false
	if raise && from != nil && old != *from && old != limits {
		raise, stale = false, true
	}
	if raise {
		action = "raised"
		if _, err := tx.ExecContext(ctx, `SET LOCAL artex.plan_ceiling_raise = 'on'`); err != nil {
			return ChatGPTPlanRequestLimits{}, err
		}
	} else {
		action = "lowered"
		next = ChatGPTPlanRequestLimits{AccountPerDay: min(old.AccountPerDay, limits.AccountPerDay), SystemPerDay: min(old.SystemPerDay, limits.SystemPerDay)}
	}
	done := func(l ChatGPTPlanRequestLimits) (ChatGPTPlanRequestLimits, error) {
		if err := tx.Commit(); err != nil {
			return ChatGPTPlanRequestLimits{}, err
		}
		if stale {
			return l, ErrChatGPTPlanCeilingRaiseStale
		}
		return l, nil
	}
	if next == old {
		return done(old)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_usage_ceiling SET account_per_day=$1, system_per_day=$2, updated_at=now()`, next.AccountPerDay, next.SystemPerDay); err != nil {
		return ChatGPTPlanRequestLimits{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_usage_ceiling_history(action,account_per_day,system_per_day,previous_account_per_day,previous_system_per_day,instance)
 VALUES($1,$2,$3,$4,$5,$6)`, action, next.AccountPerDay, next.SystemPerDay, old.AccountPerDay, old.SystemPerDay, instance); err != nil {
		return ChatGPTPlanRequestLimits{}, err
	}
	return done(next)
}

// ChatGPTPlanCeilingChange is one entry of the daily limits' history.
type ChatGPTPlanCeilingChange struct {
	Action          string    `json:"action"`
	AccountPerDay   int       `json:"account_per_day"`
	SystemPerDay    int       `json:"system_per_day"`
	PreviousAccount *int      `json:"previous_account_per_day,omitempty"`
	PreviousSystem  *int      `json:"previous_system_per_day,omitempty"`
	Instance        uuid.UUID `json:"panel_instance"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// ChatGPTPlanCeilingHistory returns the most recent changes of the stored
// daily limits, newest first.
func (d *DB) ChatGPTPlanCeilingHistory(ctx context.Context, limit int) ([]ChatGPTPlanCeilingChange, error) {
	if limit < 1 || limit > 200 {
		limit = 20
	}
	rows, err := d.QueryContext(ctx, `SELECT action, account_per_day, system_per_day, previous_account_per_day, previous_system_per_day, instance, recorded_at
 FROM chatgpt_plan_usage_ceiling_history ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanCeilingChange{}
	for rows.Next() {
		var c ChatGPTPlanCeilingChange
		if err := rows.Scan(&c.Action, &c.AccountPerDay, &c.SystemPerDay, &c.PreviousAccount, &c.PreviousSystem, &c.Instance, &c.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
