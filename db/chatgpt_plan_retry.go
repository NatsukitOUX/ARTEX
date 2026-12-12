package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrChatGPTPlanRetryBlocked reports that a retry was not authorised, or
	// that an authorised retry may not run. The wrapped text is the reason.
	// Nothing is created, released or executed.
	ErrChatGPTPlanRetryBlocked = errors.New("guarded Plan retry is blocked")
	// ErrChatGPTPlanRetryExists reports that the uncertain action already has
	// a retry attempt. A second operator decision never creates another.
	ErrChatGPTPlanRetryExists = errors.New("a retry attempt already exists for this action")
)

// ChatGPTPlanRetryTTL is how long an authorised retry may wait for its new
// execution to be admitted.
const ChatGPTPlanRetryTTL = time.Hour

// planCallSupersededSQL is true for an uncertain tool call "u" that an
// operator retry attempt has superseded. Such a call no longer keeps the task
// held: the action it stood for now runs, or is refused, as the linked attempt.
const planCallSupersededSQL = `EXISTS (SELECT 1 FROM chatgpt_plan_retry_attempts ra
 WHERE ra.original_response_id=u.response_id AND ra.original_tool_use_id=u.tool_use_id)`

func retryBlocked(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrChatGPTPlanRetryBlocked, fmt.Sprintf(format, args...))
}

// ChatGPTPlanRetryAttempt links an uncertain guarded action to the new attempt
// an operator authorised for it.
type ChatGPTPlanRetryAttempt struct {
	ID                   int64      `json:"id"`
	TaskID               int64      `json:"task_id"`
	OriginalResponseID   int64      `json:"original_response_id"`
	OriginalToolUseID    string     `json:"original_tool_use_id"`
	OriginalIntentID     int64      `json:"original_intent_id"`
	OriginalExecutionID  string     `json:"original_execution_id"`
	OriginalReceiptState string     `json:"original_receipt_state"`
	ToolName             string     `json:"tool_name"`
	InputDigest          string     `json:"input_digest"`
	RequestDigest        string     `json:"request_digest"`
	RetryIntentID        int64      `json:"retry_intent_id"`
	RetryResponseID      int64      `json:"retry_response_id"`
	RetryToolUseID       string     `json:"retry_tool_use_id"`
	Actor                string     `json:"actor"`
	SessionVersion       int64      `json:"session_version"`
	Justification        string     `json:"justification"`
	ReviewedDigest       string     `json:"reviewed_digest"`
	AuthorizedAt         time.Time  `json:"authorized_at"`
	ExpiresAt            time.Time  `json:"expires_at"`
	ExecutionID          string     `json:"execution_id,omitempty"`
	AdmittedAt           *time.Time `json:"admitted_at,omitempty"`
	// RetryCallState is the state of the re-issued tool call.
	RetryCallState string `json:"retry_call_state"`
}

const retryAttemptCols = `a.id,a.task_id,a.original_response_id,a.original_tool_use_id,a.original_intent_id,a.original_execution_id::text,
 a.original_receipt_state,a.tool_name,a.input_digest,a.request_digest,a.retry_intent_id,a.retry_response_id,a.retry_tool_use_id,
 a.actor_subject,a.session_version,a.justification,a.reviewed_digest,a.authorized_at,a.expires_at,COALESCE(a.execution_id::text,''),a.admitted_at,
 COALESCE((SELECT c.state FROM chatgpt_plan_tool_calls c WHERE c.response_id=a.retry_response_id AND c.tool_use_id=a.retry_tool_use_id),'')`

func scanRetryAttempt(scan func(...any) error) (*ChatGPTPlanRetryAttempt, error) {
	var a ChatGPTPlanRetryAttempt
	var admitted sql.NullTime
	if err := scan(&a.ID, &a.TaskID, &a.OriginalResponseID, &a.OriginalToolUseID, &a.OriginalIntentID, &a.OriginalExecutionID,
		&a.OriginalReceiptState, &a.ToolName, &a.InputDigest, &a.RequestDigest, &a.RetryIntentID, &a.RetryResponseID, &a.RetryToolUseID,
		&a.Actor, &a.SessionVersion, &a.Justification, &a.ReviewedDigest, &a.AuthorizedAt, &a.ExpiresAt, &a.ExecutionID, &admitted, &a.RetryCallState); err != nil {
		return nil, err
	}
	if admitted.Valid {
		a.AdmittedAt = &admitted.Time
	}
	return &a, nil
}

// ChatGPTPlanRetryAttempts lists the retry attempts of a task, oldest first.
func (d *DB) ChatGPTPlanRetryAttempts(ctx context.Context, taskID int64) ([]ChatGPTPlanRetryAttempt, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+retryAttemptCols+` FROM chatgpt_plan_retry_attempts a WHERE a.task_id=$1 ORDER BY a.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanRetryAttempt{}
	for rows.Next() {
		a, err := scanRetryAttempt(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ChatGPTPlanRetryAttemptForIntent returns the retry attempt whose new intent
// is intentID, or nil when the intent is not a retry.
func (d *DB) ChatGPTPlanRetryAttemptForIntent(ctx context.Context, taskID, intentID int64) (*ChatGPTPlanRetryAttempt, error) {
	a, err := scanRetryAttempt(d.QueryRowContext(ctx, `SELECT `+retryAttemptCols+` FROM chatgpt_plan_retry_attempts a WHERE a.task_id=$1 AND a.retry_intent_id=$2`, taskID, intentID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// ChatGPTPlanTaskOwner returns the consent reference of a guarded task when
// actor is its original owner. Ownership follows the immutable task identity,
// so it cannot be acquired by re-binding and survives account deletion; it
// authorises reading, never running.
func (d *DB) ChatGPTPlanTaskOwner(ctx context.Context, taskID int64, actor string) (uuid.UUID, error) {
	var run uuid.UUID
	if taskID <= 0 || actor == "" {
		return run, ErrChatGPTPlanRunUnauthorized
	}
	err := d.QueryRowContext(ctx, `SELECT run_id FROM chatgpt_plan_task_identity WHERE task_id=$1 AND actor_subject=$2`, taskID, actor).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return run, ErrChatGPTPlanRunUnauthorized
	}
	return run, err
}

// ChatGPTPlanRetryRequest is one operator decision to retry an uncertain
// action. Identity fields come from the authenticated session, the observed
// receipt from the runner; none of it is taken from the request body.
type ChatGPTPlanRetryRequest struct {
	TaskID     int64
	ResponseID int64
	ToolUseID  string

	Actor          string
	SessionVersion int64
	Instance       uuid.UUID

	Justification              string
	AcknowledgeDuplicateEffect bool
	Consent                    bool
	// ReviewedDigest identifies the outcome and evidence the operator was shown.
	ReviewedDigest string

	// ObservedExecutionID and ObservedReceiptState are what the runner reported
	// for the original execution immediately before this call.
	ObservedExecutionID  string
	ObservedReceiptState string

	// SessionID names the conversation of the new intent.
	SessionID func(explorationID, intentID int64) string
	// Message builds the stored model response that re-issues the call.
	Message func(toolUseID, toolName, input string) (message []byte, stopReason string, err error)
}

// AuthorizeChatGPTPlanRetry records an operator's decision to retry one
// uncertain guarded action and creates the linked new attempt, all in one
// transaction:
//
//   - the caller must be the task's owner, the task must be held, and consent
//     must be current for the caller's login session;
//   - the call must be uncertain, must have reached the runner, and must not
//     have a retry attempt already;
//   - the runner must have reported the original execution as started (no
//     completion) or cancelled before start; a completed, unstarted, missing or
//     mismatching receipt is ambiguous and blocks;
//   - the original intent is closed as superseded and a new intent is created
//     whose conversation begins with the original call, unchanged, under a new
//     tool-use id.
//
// Nothing runs and the hold stays. The uncertain call, its journal row, its
// admission and its receipt are not modified.
func (d *DB) AuthorizeChatGPTPlanRetry(ctx context.Context, req ChatGPTPlanRetryRequest) (*ChatGPTPlanRetryAttempt, error) {
	why := strings.TrimSpace(req.Justification)
	if req.TaskID <= 0 || req.ResponseID <= 0 || req.ToolUseID == "" || req.Actor == "" || req.Instance == uuid.Nil || req.SessionID == nil || req.Message == nil {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	if why == "" || len(why) > 4096 {
		return nil, retryBlocked("a justification is required")
	}
	if !req.AcknowledgeDuplicateEffect {
		return nil, retryBlocked("the possible duplicate external effect was not acknowledged")
	}
	if !req.Consent {
		return nil, retryBlocked("retry consent was not given")
	}
	if len(req.ReviewedDigest) != 64 {
		return nil, retryBlocked("the action's outcome and evidence were not reviewed")
	}
	observed, err := uuid.Parse(req.ObservedExecutionID)
	if err != nil || observed == uuid.Nil {
		return nil, retryBlocked("the runner receipt of the original execution was not read")
	}
	if req.ObservedReceiptState != "started" && req.ObservedReceiptState != "not_executed" {
		return nil, retryBlocked("the runner reports the original execution as %q; only a started or cancelled execution can be retried", req.ObservedReceiptState)
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	// The task row is locked first: concurrent decisions on one task run one
	// after the other, and the second sees the first one's attempt.
	var (
		explorationID       int64
		runID               uuid.UUID
		owner, model        string
		accountID, profile  int64
		held, consentOK, me bool
		status              string
	)
	err = tx.QueryRowContext(ctx, `SELECT t.exploration_id,i.run_id,i.actor_subject,i.account_id,i.profile_id,i.model,t.status,
 EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=t.id),
 `+planAuthorizationCurrentSQL+`,
 EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations a WHERE a.task_id=t.id AND a.run_id=i.run_id
   AND a.actor_subject=$2 AND a.session_version=$3 AND a.revoked_at IS NULL AND a.expires_at>now())
 FROM tasks t JOIN chatgpt_plan_task_identity i ON i.task_id=t.id WHERE t.id=$1 FOR UPDATE OF t`, req.TaskID, req.Actor, req.SessionVersion).
		Scan(&explorationID, &runID, &owner, &accountID, &profile, &model, &status, &held, &consentOK, &me)
	if errors.Is(err, sql.ErrNoRows) || err == nil && owner != req.Actor {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	if err != nil {
		return nil, err
	}
	// A decision that was already taken is reported as such, whatever has
	// happened to the task since.
	if existing, err := scanRetryAttempt(tx.QueryRowContext(ctx, `SELECT `+retryAttemptCols+` FROM chatgpt_plan_retry_attempts a
 WHERE a.task_id=$1 AND a.original_response_id=$2 AND a.original_tool_use_id=$3`, req.TaskID, req.ResponseID, req.ToolUseID).Scan); err == nil {
		return existing, ErrChatGPTPlanRetryExists
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	switch {
	case status == "done" || status == "failed" || status == "timeout":
		return nil, retryBlocked("the task has ended")
	case !held:
		return nil, retryBlocked("the task is not held; an action can be retried only while its task is stopped")
	case !consentOK || !me:
		return nil, retryBlocked("consent for this task is revoked, expired, or belongs to another login session")
	}

	var (
		tool, input, inputDigest, state, session string
		intentID                                 int64
		dispatched                               bool
	)
	err = tx.QueryRowContext(ctx, `SELECT c.tool_name,c.input,c.input_digest,c.state,COALESCE(c.intent_id,0),c.dispatched,c.session_id
 FROM chatgpt_plan_tool_calls c JOIN chatgpt_plan_model_responses r ON r.id=c.response_id AND r.task_id=c.task_id
 WHERE c.response_id=$1 AND c.tool_use_id=$2 AND c.task_id=$3 FOR UPDATE OF c`, req.ResponseID, req.ToolUseID, req.TaskID).
		Scan(&tool, &input, &inputDigest, &state, &intentID, &dispatched, &session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, retryBlocked("this task has no such tool call")
	}
	if err != nil {
		return nil, err
	}
	if state != PlanCallUncertain {
		return nil, retryBlocked("the call is %s, not uncertain; it is continued by resume, not by retry", state)
	}
	if !dispatched || intentID <= 0 {
		return nil, retryBlocked("the call never reached the sandbox dispatch; only a sandbox action can be retried")
	}
	var unresolved int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM chatgpt_plan_tool_calls WHERE response_id=$1 AND tool_use_id<>$2 AND state IN ('received','executing')`, req.ResponseID, req.ToolUseID).Scan(&unresolved); err != nil {
		return nil, err
	}
	if unresolved > 0 {
		return nil, retryBlocked("%d other tool call(s) of the same model response are unresolved", unresolved)
	}
	var executionID, requestDigest string
	err = tx.QueryRowContext(ctx, `SELECT execution_id::text,request_digest FROM chatgpt_plan_runner_admissions WHERE task_id=$1 AND intent_id=$2`, req.TaskID, intentID).Scan(&executionID, &requestDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, retryBlocked("the action has no runner admission")
	}
	if err != nil {
		return nil, err
	}
	if executionID != observed.String() {
		return nil, retryBlocked("the runner receipt that was read is not the receipt of the admitted execution")
	}
	var assessed sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT outcome FROM chatgpt_plan_action_assessments WHERE task_id=$1 AND intent_id=$2)`, req.TaskID, intentID).Scan(&assessed); err != nil {
		return nil, err
	}
	if assessed.String == "confirmed_completed" {
		return nil, retryBlocked("an operator assessment records this action as completed; retrying it contradicts that record")
	}

	// The original intent ends here. It is not reopened: its conversation holds
	// the uncertain call and must not continue.
	var priority int
	err = tx.QueryRowContext(ctx, `UPDATE exploration_nodes SET state='blocked', unclaim_token=NULL, completed_at=now(), content_version=content_version+1,
 blocked_reason='Guarded action outcome uncertain; superseded by an operator-authorized retry attempt'
 WHERE id=$1 AND exploration_id=$2 AND kind='intent' AND state IN ('open','running','paused','blocked') RETURNING priority`, intentID, explorationID).Scan(&priority)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, retryBlocked("the action's intent is no longer in a state that can be superseded")
	}
	if err != nil {
		return nil, err
	}

	var attemptID int64
	if err := tx.QueryRowContext(ctx, `SELECT nextval(pg_get_serial_sequence('chatgpt_plan_retry_attempts','id'))`).Scan(&attemptID); err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(map[string]any{
		"summary": fmt.Sprintf("Operator-authorized retry (attempt %d) of %s from intent #%d, whose outcome is uncertain. The original call is re-issued unchanged and needs a new human approval.",
			attemptID, tool, intentID),
		"retry_attempt": attemptID, "retry_of_intent": intentID,
	})
	var retryIntent int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO exploration_nodes(exploration_id,kind,payload,priority,state,origin) VALUES($1,'intent',$2,$3,'open','operator_retry') RETURNING id`,
		explorationID, string(payload), priority).Scan(&retryIntent); err != nil {
		return nil, err
	}
	// Like a seeded intent, it traces back to the task's origin fact. The link to
	// the original action is the attempt row, not a graph edge.
	if _, err := tx.ExecContext(ctx, `INSERT INTO exploration_edges(exploration_id,src_id,rel,dst_id)
 SELECT $1,n.id,$2,$3 FROM exploration_nodes n WHERE n.exploration_id=$1 AND n.kind='fact' AND n.state='origin' ORDER BY n.id LIMIT 1
 ON CONFLICT DO NOTHING`, explorationID, RelDerivedFrom, retryIntent); err != nil {
		return nil, err
	}

	// A tool-use id must be new within the task. The original id stays
	// recognisable in it.
	base := req.ToolUseID
	if len(base) > 200 {
		base = base[:200]
	}
	retryToolUse := fmt.Sprintf("%s_retry%d", base, attemptID)
	retrySession := req.SessionID(explorationID, retryIntent)
	message, stopReason, err := req.Message(retryToolUse, tool, input)
	if err != nil || len(message) == 0 || retrySession == "" {
		return nil, retryBlocked("the original call could not be re-issued")
	}
	sum := sha256.Sum256(message)
	var retryResponse int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_model_responses(task_id,session_id,run_id,actor_subject,account_id,profile_id,model,message,message_digest,stop_reason,instance)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10,$11) RETURNING id`, req.TaskID, retrySession, runID, owner, accountID, profile, model,
		string(message), hex.EncodeToString(sum[:]), stopReason, req.Instance).Scan(&retryResponse); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_tool_calls(response_id,task_id,session_id,tool_use_id,ordinal,tool_name,input,input_digest)
 VALUES($1,$2,$3,$4,0,$5,$6,$7)`, retryResponse, req.TaskID, retrySession, retryToolUse, tool, input, inputDigest); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_retry_attempts(id,task_id,original_response_id,original_tool_use_id,original_intent_id,original_execution_id,
 original_receipt_state,tool_name,input_digest,request_digest,retry_intent_id,retry_response_id,retry_tool_use_id,actor_subject,session_version,run_id,
 justification,duplicate_effect_acknowledged,consent,reviewed_digest,expires_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,true,true,$18,now()+$19*INTERVAL '1 second')`,
		attemptID, req.TaskID, req.ResponseID, req.ToolUseID, intentID, observed, req.ObservedReceiptState, tool, inputDigest, requestDigest,
		retryIntent, retryResponse, retryToolUse, req.Actor, req.SessionVersion, runID, why, req.ReviewedDigest, ChatGPTPlanRetryTTL.Seconds()); err != nil {
		return nil, err
	}
	// The response that asked for the uncertain call closes once none of its
	// calls is left without a result or an attempt.
	if _, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_model_responses r SET state='closed', closed_at=now() WHERE r.id=$1 AND r.state='open'
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_tool_calls u WHERE u.response_id=r.id AND u.state<>'completed' AND NOT (u.state='uncertain' AND `+planCallSupersededSQL+`))`, req.ResponseID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_operator_decisions(task_id,actor_subject,session_version,decision,justification,outcome,detail,response_id,tool_use_id,attempt_id)
 VALUES($1,$2,$3,'retry',$4,'accepted',$5,$6,$7,$8)`, req.TaskID, req.Actor, req.SessionVersion, why,
		fmt.Sprintf("retry attempt %d: intent %d re-issues %s as %s; original execution %s (%s) is preserved", attemptID, retryIntent, tool, retryToolUse, executionID, req.ObservedReceiptState),
		req.ResponseID, req.ToolUseID, attemptID); err != nil {
		return nil, err
	}
	attempt, err := scanRetryAttempt(tx.QueryRowContext(ctx, `SELECT `+retryAttemptCols+` FROM chatgpt_plan_retry_attempts a WHERE a.id=$1`, attemptID).Scan)
	if err != nil {
		return nil, err
	}
	return attempt, tx.Commit()
}

// BindChatGPTPlanRetryAdmission admits the new execution of a retry attempt.
// In one transaction it re-checks the attempt (not yet admitted, not lapsed,
// same operator login session, same tool call, same sandbox request as the
// original admission), writes the runner admission under the conditions every
// guarded admission is written under, requires and records exactly one human
// approval of the re-issued call, and links the new execution to the attempt.
// A failure writes nothing; the caller must not start the execution.
func (d *DB) BindChatGPTPlanRetryAdmission(ctx context.Context, taskID, intentID int64, executionID, digest string, sessionVersion int64, toolUseID string) error {
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil {
		return ErrChatGPTPlanActionReconciliation
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var (
		attemptID                     int64
		admitted, lapsed, sameSession bool
		wantDigest, wantToolUse       string
		original                      string
		callReady                     bool
	)
	err = tx.QueryRowContext(ctx, `SELECT a.id, a.execution_id IS NOT NULL, a.expires_at<=now(), a.session_version=$3, a.request_digest, a.retry_tool_use_id, a.original_execution_id::text,
 EXISTS(SELECT 1 FROM chatgpt_plan_tool_calls c JOIN chatgpt_plan_model_responses r ON r.id=c.response_id AND r.state='open'
   WHERE c.response_id=a.retry_response_id AND c.tool_use_id=a.retry_tool_use_id AND c.state='executing' AND c.dispatched AND c.intent_id=a.retry_intent_id)
 FROM chatgpt_plan_retry_attempts a WHERE a.task_id=$1 AND a.retry_intent_id=$2 FOR UPDATE OF a`, taskID, intentID, sessionVersion).
		Scan(&attemptID, &admitted, &lapsed, &sameSession, &wantDigest, &wantToolUse, &original, &callReady)
	if errors.Is(err, sql.ErrNoRows) {
		return retryBlocked("the intent is not a retry attempt")
	}
	if err != nil {
		return err
	}
	switch {
	case admitted:
		return retryBlocked("the retry attempt already has an execution")
	case lapsed:
		return retryBlocked("the retry authorization has lapsed")
	case !sameSession:
		return retryBlocked("the operator's login session changed after the retry was authorized")
	case toolUseID == "" || toolUseID != wantToolUse || !callReady:
		return retryBlocked("the dispatching call is not the re-issued call of the retry attempt")
	case digest != wantDigest:
		return retryBlocked("the retried request differs from the originally admitted request (arguments or scope changed)")
	case original == id.String():
		return retryBlocked("the runner returned the original execution")
	}
	if err := bindPlanRunnerAdmission(ctx, tx, taskID, intentID, id, digest, sessionVersion); err != nil {
		if errors.Is(err, ErrChatGPTPlanActionReconciliation) {
			return retryBlocked("consent, login session, hold or intent state does not permit the admission")
		}
		return err
	}
	bound, err := bindPlanActionCall(ctx, tx, taskID, intentID, toolUseID)
	if err != nil {
		return err
	}
	if !bound {
		return retryBlocked("the re-issued call has no single human approval")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_retry_attempts SET execution_id=$2, admitted_at=now() WHERE id=$1`, attemptID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ChatGPTPlanRecoveryCall is a tool call as the operator's recovery view shows
// it: every call of a suspended response, and every uncertain call.
type ChatGPTPlanRecoveryCall struct {
	ResponseID    int64
	ResponseState string
	SessionID     string
	Call          ChatGPTPlanToolCall
	UpdatedAt     time.Time
}

// ChatGPTPlanRecoveryCalls lists the tool calls that matter to recovery.
func (d *DB) ChatGPTPlanRecoveryCalls(ctx context.Context, taskID int64) ([]ChatGPTPlanRecoveryCall, error) {
	rows, err := d.QueryContext(ctx, `SELECT r.id,r.state,r.session_id,c.tool_use_id,c.ordinal,c.tool_name,c.input,c.input_digest,c.state,COALESCE(c.intent_id,0),c.dispatched,c.attempts,c.reason,c.updated_at
 FROM chatgpt_plan_tool_calls c JOIN chatgpt_plan_model_responses r ON r.id=c.response_id
 WHERE c.task_id=$1 AND (r.state='open' OR c.state='uncertain') ORDER BY r.id,c.ordinal`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanRecoveryCall{}
	for rows.Next() {
		var c ChatGPTPlanRecoveryCall
		if err := rows.Scan(&c.ResponseID, &c.ResponseState, &c.SessionID, &c.Call.ToolUseID, &c.Call.Ordinal, &c.Call.ToolName, &c.Call.Input, &c.Call.InputDigest,
			&c.Call.State, &c.Call.IntentID, &c.Call.Dispatched, &c.Call.Attempts, &c.Call.Reason, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChatGPTPlanExecutionEvidence is what ARTEX holds for one admitted execution.
type ChatGPTPlanExecutionEvidence struct {
	SessionRecorded  bool     `json:"session_recorded"`
	Exclusive        bool     `json:"exclusive"`
	Sealed           bool     `json:"sealed"`
	Captures         int      `json:"captures"`
	CompleteCaptures int      `json:"complete_captures"`
	Exchanges        []string `json:"exchanges"`
}

// ChatGPTPlanExecutionEvidenceFor reads the capture session and captures
// recorded for an execution of a task.
func (d *DB) ChatGPTPlanExecutionEvidenceFor(ctx context.Context, taskID int64, executionID string) (ChatGPTPlanExecutionEvidence, error) {
	e := ChatGPTPlanExecutionEvidence{Exchanges: []string{}}
	id, err := uuid.Parse(executionID)
	if err != nil {
		return e, ErrChatGPTPlanLineage
	}
	err = d.QueryRowContext(ctx, `SELECT exclusive,sealed FROM chatgpt_plan_execution_sessions WHERE execution_id=$1 AND task_id=$2`, id, taskID).Scan(&e.Exclusive, &e.Sealed)
	if err == nil {
		e.SessionRecorded = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	rows, err := d.QueryContext(ctx, `SELECT exchange_id,complete FROM chatgpt_plan_execution_captures WHERE execution_id=$1 AND task_id=$2 ORDER BY recorded_at,exchange_id LIMIT 200`, id, taskID)
	if err != nil {
		return e, err
	}
	defer rows.Close()
	for rows.Next() {
		var exchange string
		var complete bool
		if err := rows.Scan(&exchange, &complete); err != nil {
			return e, err
		}
		e.Captures++
		if complete {
			e.CompleteCaptures++
		}
		e.Exchanges = append(e.Exchanges, exchange)
	}
	return e, rows.Err()
}

// ChatGPTPlanRecoveryBlock is one recorded reason a guarded task was held.
type ChatGPTPlanRecoveryBlock struct {
	IntentID       int64     `json:"intent_id,omitempty"`
	ToolUseID      string    `json:"tool_use_id,omitempty"`
	ExecutionID    string    `json:"execution_id,omitempty"`
	Classification string    `json:"classification"`
	Reason         string    `json:"reason"`
	RecordedAt     time.Time `json:"recorded_at"`
}

// ChatGPTPlanRecoveryBlocks lists the most recent recovery blocks of a task.
func (d *DB) ChatGPTPlanRecoveryBlocks(ctx context.Context, taskID int64) ([]ChatGPTPlanRecoveryBlock, error) {
	rows, err := d.QueryContext(ctx, `SELECT COALESCE(intent_id,0),tool_use_id,COALESCE(execution_id::text,''),classification,reason,recorded_at
 FROM chatgpt_plan_recovery_blocks WHERE task_id=$1 ORDER BY id DESC LIMIT 200`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanRecoveryBlock{}
	for rows.Next() {
		var b ChatGPTPlanRecoveryBlock
		if err := rows.Scan(&b.IntentID, &b.ToolUseID, &b.ExecutionID, &b.Classification, &b.Reason, &b.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ChatGPTPlanOperatorDecision is one recorded resume or retry decision.
type ChatGPTPlanOperatorDecision struct {
	ID             int64     `json:"id"`
	Actor          string    `json:"actor"`
	SessionVersion int64     `json:"session_version"`
	Decision       string    `json:"decision"`
	Justification  string    `json:"justification"`
	Outcome        string    `json:"outcome"`
	Detail         string    `json:"detail"`
	ResponseID     int64     `json:"response_id,omitempty"`
	ToolUseID      string    `json:"tool_use_id,omitempty"`
	AttemptID      int64     `json:"attempt_id,omitempty"`
	DecidedAt      time.Time `json:"decided_at"`
}

// RecordChatGPTPlanOperatorDecision appends an operator decision and what came
// of it. Only the task's owner can have one recorded. It grants nothing.
func (d *DB) RecordChatGPTPlanOperatorDecision(ctx context.Context, taskID int64, actor string, sessionVersion int64, decision, justification, outcome, detail string, responseID int64, toolUseID string) error {
	justification = strings.TrimSpace(justification)
	if len(detail) > 4000 {
		detail = detail[:4000]
	}
	var response any
	if responseID > 0 {
		response = responseID
	}
	res, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_operator_decisions(task_id,actor_subject,session_version,decision,justification,outcome,detail,response_id,tool_use_id)
 SELECT i.task_id,$2,$3,$4,$5,$6,$7,$8,$9 FROM chatgpt_plan_task_identity i WHERE i.task_id=$1 AND i.actor_subject=$2`,
		taskID, actor, sessionVersion, decision, justification, outcome, detail, response, toolUseID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err == nil {
			err = ErrChatGPTPlanRunUnauthorized
		}
		return err
	}
	return nil
}

// ChatGPTPlanOperatorDecisions lists the most recent operator decisions.
func (d *DB) ChatGPTPlanOperatorDecisions(ctx context.Context, taskID int64) ([]ChatGPTPlanOperatorDecision, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,actor_subject,session_version,decision,justification,outcome,detail,COALESCE(response_id,0),tool_use_id,COALESCE(attempt_id,0),decided_at
 FROM chatgpt_plan_operator_decisions WHERE task_id=$1 ORDER BY id DESC LIMIT 200`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanOperatorDecision{}
	for rows.Next() {
		var v ChatGPTPlanOperatorDecision
		if err := rows.Scan(&v.ID, &v.Actor, &v.SessionVersion, &v.Decision, &v.Justification, &v.Outcome, &v.Detail, &v.ResponseID, &v.ToolUseID, &v.AttemptID, &v.DecidedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ChatGPTPlanResumeClaim is one row of the task-ownership audit trail.
type ChatGPTPlanResumeClaim struct {
	Instance       string     `json:"instance"`
	Actor          string     `json:"actor"`
	SessionVersion int64      `json:"session_version"`
	Kind           string     `json:"kind"`
	ClaimedAt      time.Time  `json:"claimed_at"`
	Outcome        string     `json:"outcome"`
	Detail         string     `json:"detail"`
	DecidedAt      *time.Time `json:"decided_at,omitempty"`
	ReleasedAt     *time.Time `json:"released_at,omitempty"`
}

// ChatGPTPlanResumeClaims lists the most recent ownership claims of a task.
func (d *DB) ChatGPTPlanResumeClaims(ctx context.Context, taskID int64) ([]ChatGPTPlanResumeClaim, error) {
	rows, err := d.QueryContext(ctx, `SELECT instance::text,actor_subject,session_version,kind,claimed_at,outcome,detail,decided_at,released_at
 FROM chatgpt_plan_resume_claims WHERE task_id=$1 ORDER BY id DESC LIMIT 100`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanResumeClaim{}
	for rows.Next() {
		var c ChatGPTPlanResumeClaim
		var decided, released sql.NullTime
		if err := rows.Scan(&c.Instance, &c.Actor, &c.SessionVersion, &c.Kind, &c.ClaimedAt, &c.Outcome, &c.Detail, &decided, &released); err != nil {
			return nil, err
		}
		if decided.Valid {
			c.DecidedAt = &decided.Time
		}
		if released.Valid {
			c.ReleasedAt = &released.Time
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChatGPTPlanTaskHeld reports whether the recovery hold is on the task.
func (d *DB) ChatGPTPlanTaskHeld(ctx context.Context, taskID int64) (bool, error) {
	var held bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds WHERE task_id=$1)`, taskID).Scan(&held)
	return held, err
}

// ChatGPTPlanHeldTasks returns the ids of every guarded task that is held.
// The table has one row per held task, so this is small.
func (d *DB) ChatGPTPlanHeldTasks(ctx context.Context) (map[int64]bool, error) {
	rows, err := d.QueryContext(ctx, `SELECT task_id FROM chatgpt_plan_recovery_holds`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		held[id] = true
	}
	return held, rows.Err()
}

// ChatGPTPlanActionAssessmentFor returns the operator assessment of an action.
func (d *DB) ChatGPTPlanActionAssessmentFor(ctx context.Context, taskID, intentID int64) (*ChatGPTPlanActionAssessment, error) {
	var a ChatGPTPlanActionAssessment
	err := d.QueryRowContext(ctx, `SELECT actor_subject,session_version,outcome,justification,decided_at FROM chatgpt_plan_action_assessments WHERE task_id=$1 AND intent_id=$2`, taskID, intentID).
		Scan(&a.Actor, &a.SessionVersion, &a.Outcome, &a.Justification, &a.DecidedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}
