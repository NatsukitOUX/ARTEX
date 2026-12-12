package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/google/uuid"
)

var (
	// ErrChatGPTPlanContinuation reports a continuation record that is missing,
	// does not match the call being made, or cannot make the requested
	// transition. The caller must not run the tool.
	ErrChatGPTPlanContinuation = errors.New("guarded Plan tool call has no matching durable continuation")
	// ErrChatGPTPlanTaskClaimed reports that another panel process owns the task.
	ErrChatGPTPlanTaskClaimed = errors.New("guarded Plan task is owned by another panel process")
)

// Tool call states of chatgpt_plan_tool_calls.
const (
	PlanCallReceived  = "received"
	PlanCallExecuting = "executing"
	PlanCallCompleted = "completed"
	PlanCallUncertain = "uncertain"
)

// planAuthorizationCurrentSQL is the consent check shared by every
// continuation boundary. It expects the task id as "t.id".
const planAuthorizationCurrentSQL = `EXISTS (SELECT 1 FROM chatgpt_plan_run_authorizations a
    JOIN chatgpt_plan_task_identity i ON i.task_id=a.task_id AND i.run_id=a.run_id AND i.actor_subject=a.actor_subject
      AND i.account_id=a.account_id AND i.profile_id=a.profile_id AND i.model=a.model
    JOIN chatgpt_plan_credentials c ON c.id=a.account_id
    JOIN chatgpt_plan_model_profiles p ON p.id=a.profile_id
    WHERE a.task_id=t.id AND a.revoked_at IS NULL AND a.expires_at>now()
    AND a.authorization_scope='synthetic_local_fixture' AND c.owner_subject=a.actor_subject
    AND p.account_id=a.account_id AND p.model=a.model
    AND p.credential_type='chatgpt_plan_oauth' AND c.token_type='Bearer'
    AND c.expires_at>now() AND c.access_token<>'' AND c.refresh_token<>''
    AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' '))
    AND 'resource.invoke'=ANY(string_to_array(c.scopes,' ')))`

// PlanInputDigest is the digest of tool arguments used by the continuation
// journal. JSON is canonicalised so formatting differences do not matter;
// anything that is not JSON is hashed as it is.
func PlanInputDigest(input []byte) string {
	var value any
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	if dec.Decode(&value) == nil {
		if canonical, err := json.Marshal(value); err == nil {
			input = canonical
		}
	}
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])
}

// ChatGPTPlanToolCall is one tool call of a stored model response.
type ChatGPTPlanToolCall struct {
	ToolUseID     string
	Ordinal       int
	ToolName      string
	Input         string
	InputDigest   string
	State         string
	IntentID      int64
	Dispatched    bool
	Attempts      int
	Result        []byte
	ResultIsError bool
	Reason        string
}

// ChatGPTPlanModelResponse is a stored model response with its tool calls.
type ChatGPTPlanModelResponse struct {
	ID         int64
	TaskID     int64
	SessionID  string
	Message    []byte
	StopReason string
	Instance   string
	Calls      []ChatGPTPlanToolCall
}

// StoreChatGPTPlanModelResponse persists a model response that requests tools.
// It is called before the response reaches the agent loop, so before any
// approval request or tool body. The consent reference is copied from the task
// identity and the row is refused when consent is no longer current, when the
// task is held, or when the conversation already has a suspended response.
func (d *DB) StoreChatGPTPlanModelResponse(ctx context.Context, taskID int64, sessionID string, instance uuid.UUID, message []byte, stopReason string, calls []ChatGPTPlanToolCall) (int64, error) {
	if taskID <= 0 || sessionID == "" || instance == uuid.Nil || len(message) == 0 || len(calls) == 0 {
		return 0, ErrChatGPTPlanContinuation
	}
	seen := make(map[string]bool, len(calls))
	for _, c := range calls {
		if c.ToolUseID == "" || c.ToolName == "" || seen[c.ToolUseID] {
			return 0, ErrChatGPTPlanContinuation
		}
		seen[c.ToolUseID] = true
	}
	sum := sha256.Sum256(message)
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_model_responses(task_id,session_id,run_id,actor_subject,account_id,profile_id,model,message,message_digest,stop_reason,instance)
SELECT t.id,$2,i.run_id,i.actor_subject,i.account_id,i.profile_id,i.model,$3::jsonb,$4,$5,$6
FROM tasks t JOIN chatgpt_plan_task_identity i ON i.task_id=t.id
WHERE t.id=$1 AND t.status NOT IN ('done','failed','timeout')
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=t.id)
 AND `+planAuthorizationCurrentSQL+`
ON CONFLICT DO NOTHING RETURNING id`, taskID, sessionID, string(message), hex.EncodeToString(sum[:]), stopReason, instance).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrChatGPTPlanContinuation
	}
	if err != nil {
		return 0, err
	}
	for n, c := range calls {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chatgpt_plan_tool_calls(response_id,task_id,session_id,tool_use_id,ordinal,tool_name,input,input_digest)
VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, id, taskID, sessionID, c.ToolUseID, n, c.ToolName, c.Input, PlanInputDigest([]byte(c.Input))); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func scanPlanCalls(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, responseID int64) ([]ChatGPTPlanToolCall, error) {
	rows, err := q.QueryContext(ctx, `SELECT tool_use_id,ordinal,tool_name,input,input_digest,state,COALESCE(intent_id,0),dispatched,attempts,COALESCE(result::text,''),COALESCE(result_is_error,false),reason
FROM chatgpt_plan_tool_calls WHERE response_id=$1 ORDER BY ordinal`, responseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatGPTPlanToolCall
	for rows.Next() {
		var c ChatGPTPlanToolCall
		var result string
		if err := rows.Scan(&c.ToolUseID, &c.Ordinal, &c.ToolName, &c.Input, &c.InputDigest, &c.State, &c.IntentID, &c.Dispatched, &c.Attempts, &result, &c.ResultIsError, &c.Reason); err != nil {
			return nil, err
		}
		c.Result = []byte(result)
		out = append(out, c)
	}
	return out, rows.Err()
}

// OpenChatGPTPlanModelResponse returns the suspended response of a
// conversation, or nil when there is none.
func (d *DB) OpenChatGPTPlanModelResponse(ctx context.Context, taskID int64, sessionID string) (*ChatGPTPlanModelResponse, error) {
	r := ChatGPTPlanModelResponse{TaskID: taskID, SessionID: sessionID}
	var message string
	err := d.QueryRowContext(ctx, `SELECT id,message::text,stop_reason,instance::text FROM chatgpt_plan_model_responses
WHERE task_id=$1 AND session_id=$2 AND state='open'`, taskID, sessionID).Scan(&r.ID, &message, &r.StopReason, &r.Instance)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Message = []byte(message)
	if r.Calls, err = scanPlanCalls(ctx, d, r.ID); err != nil {
		return nil, err
	}
	return &r, nil
}

// OpenChatGPTPlanModelResponses lists every suspended response of a task.
func (d *DB) OpenChatGPTPlanModelResponses(ctx context.Context, taskID int64) ([]ChatGPTPlanModelResponse, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,session_id,message::text,stop_reason,instance::text FROM chatgpt_plan_model_responses
WHERE task_id=$1 AND state='open' ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	var out []ChatGPTPlanModelResponse
	for rows.Next() {
		r := ChatGPTPlanModelResponse{TaskID: taskID}
		var message string
		if err := rows.Scan(&r.ID, &r.SessionID, &message, &r.StopReason, &r.Instance); err != nil {
			rows.Close()
			return nil, err
		}
		r.Message = []byte(message)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for n := range out {
		if out[n].Calls, err = scanPlanCalls(ctx, d, out[n].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AdoptChatGPTPlanModelResponse records that the running process took over a
// response suspended by an earlier one.
func (d *DB) AdoptChatGPTPlanModelResponse(ctx context.Context, id int64, instance uuid.UUID) error {
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_model_responses SET instance=$2 WHERE id=$1 AND state='open'`, id, instance)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err == nil {
			err = ErrChatGPTPlanContinuation
		}
		return err
	}
	return nil
}

// CloseChatGPTPlanModelResponse closes a response whose tool calls all have a
// recorded result. The database refuses it otherwise.
func (d *DB) CloseChatGPTPlanModelResponse(ctx context.Context, id int64) error {
	_, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_model_responses SET state='closed', closed_at=now() WHERE id=$1 AND state='open'`, id)
	return err
}

// SuspendedChatGPTPlanResponsesElsewhere counts responses of the task that an
// earlier process left suspended in conversations other than sessionID. While
// one exists, no new model response may be requested for the task.
func (d *DB) SuspendedChatGPTPlanResponsesElsewhere(ctx context.Context, taskID int64, sessionID string, instance uuid.UUID) (int, error) {
	var n int
	err := d.QueryRowContext(ctx, `SELECT count(*) FROM chatgpt_plan_model_responses
WHERE task_id=$1 AND state='open' AND session_id<>$2 AND instance<>$3`, taskID, sessionID, instance).Scan(&n)
	return n, err
}

// BeginChatGPTPlanToolCall moves a stored call into its tool body. The call
// must be the stored one: same conversation, tool-use id, tool and arguments.
// The returned row carries the state found BEFORE this entry, which tells the
// caller whether an earlier process already entered the body, and the attempt
// counter after it. A call with a recorded outcome is returned unchanged.
func (d *DB) BeginChatGPTPlanToolCall(ctx context.Context, taskID int64, sessionID, toolUseID, toolName string, input []byte, intentID int64) (ChatGPTPlanToolCall, error) {
	var c ChatGPTPlanToolCall
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return c, err
	}
	defer tx.Rollback() //nolint:errcheck
	var result string
	var responseState string // always 'open': the lookup is confined to the suspended response
	err = tx.QueryRowContext(ctx, `SELECT c.tool_use_id,c.ordinal,c.tool_name,c.input,c.input_digest,c.state,COALESCE(c.intent_id,0),c.dispatched,c.attempts,COALESCE(c.result::text,''),COALESCE(c.result_is_error,false),c.reason,r.state
FROM chatgpt_plan_tool_calls c JOIN chatgpt_plan_model_responses r ON r.id=c.response_id
WHERE c.task_id=$1 AND c.session_id=$2 AND c.tool_use_id=$3 AND r.state='open' FOR UPDATE OF c`, taskID, sessionID, toolUseID).
		Scan(&c.ToolUseID, &c.Ordinal, &c.ToolName, &c.Input, &c.InputDigest, &c.State, &c.IntentID, &c.Dispatched, &c.Attempts, &result, &c.ResultIsError, &c.Reason, &responseState)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrChatGPTPlanContinuation
	}
	if err != nil {
		return c, err
	}
	c.Result = []byte(result)
	if c.ToolName != toolName || c.InputDigest != PlanInputDigest(input) || (c.IntentID != 0 && c.IntentID != intentID) {
		return c, ErrChatGPTPlanContinuation
	}
	if c.State == PlanCallCompleted || c.State == PlanCallUncertain {
		return c, tx.Commit()
	}
	var intent any
	if intentID > 0 {
		intent = intentID
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_tool_calls SET state='executing', attempts=attempts+1, intent_id=COALESCE(intent_id,$4::bigint)
WHERE task_id=$1 AND session_id=$2 AND tool_use_id=$3 AND response_id=(SELECT id FROM chatgpt_plan_model_responses WHERE task_id=$1 AND session_id=$2 AND state='open')`, taskID, sessionID, toolUseID, intent); err != nil {
		return c, err
	}
	c.Attempts++
	if c.IntentID == 0 {
		c.IntentID = intentID
	}
	return c, tx.Commit()
}

// CompleteChatGPTPlanToolCall records the result the model is told.
func (d *DB) CompleteChatGPTPlanToolCall(ctx context.Context, taskID int64, sessionID, toolUseID string, result []byte, isError bool) error {
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_tool_calls SET state='completed', result=$4::jsonb, result_is_error=$5
WHERE task_id=$1 AND session_id=$2 AND tool_use_id=$3 AND state='executing' AND response_id=(SELECT id FROM chatgpt_plan_model_responses WHERE task_id=$1 AND session_id=$2 AND state='open')`, taskID, sessionID, toolUseID, string(result), isError)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err == nil {
			err = ErrChatGPTPlanContinuation
		}
		return err
	}
	return nil
}

// MarkChatGPTPlanToolCallUncertain records that the call's external effect can
// neither be confirmed nor excluded. The state is terminal.
func (d *DB) MarkChatGPTPlanToolCallUncertain(ctx context.Context, taskID int64, sessionID, toolUseID, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "outcome unknown"
	}
	_, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_tool_calls SET state='uncertain', reason=$4
WHERE task_id=$1 AND session_id=$2 AND tool_use_id=$3 AND state='executing' AND response_id=(SELECT id FROM chatgpt_plan_model_responses WHERE task_id=$1 AND session_id=$2 AND state='open')`, taskID, sessionID, toolUseID, reason)
	return err
}

// RecordChatGPTPlanRecoveryBlock stores why a guarded task cannot continue.
func (d *DB) RecordChatGPTPlanRecoveryBlock(ctx context.Context, taskID, intentID int64, toolUseID, executionID, classification, reason string) error {
	var intent, execution any
	if intentID > 0 {
		intent = intentID
	}
	if id, err := uuid.Parse(executionID); err == nil && id != uuid.Nil {
		execution = id
	}
	_, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_recovery_blocks(task_id,intent_id,tool_use_id,execution_id,classification,reason)
VALUES($1,$2,$3,$4,$5,$6)`, taskID, intent, toolUseID, execution, classification, reason)
	return err
}

// HoldChatGPTPlanTask places the recovery hold on a guarded task that is still
// running, for an action whose outcome became uncertain without a restart.
func (d *DB) HoldChatGPTPlanTask(ctx context.Context, taskID int64) error {
	return d.HoldRecoveredChatGPTPlanTask(ctx, taskID)
}

// MarkChatGPTPlanSandboxDispatchForCall is MarkChatGPTPlanSandboxDispatch for
// a tool call that has a durable continuation. The action-journal row and the
// call's dispatched flag are written in one transaction.
//
// When the journal row already exists, the dispatch is accepted as a
// resumption only for the very call that wrote it: same task, intent,
// conversation and tool-use id, already dispatched, and entered again by a
// later process (attempts > 1). resumed is then true and the caller must
// consult the runner before doing anything. Every other repeat is refused as
// before.
func (d *DB) MarkChatGPTPlanSandboxDispatchForCall(ctx context.Context, taskID, runTaskID, explorationID, intentID int64, sessionID, toolUseID string) (resumed bool, err error) {
	guarded, err := d.IsChatGPTPlanTask(ctx, taskID)
	if err != nil {
		return false, err
	}
	if !guarded {
		return false, nil
	}
	if taskID <= 0 || runTaskID != taskID || explorationID <= 0 || intentID <= 0 {
		return false, ErrChatGPTPlanActionReconciliation
	}
	linked := sessionID != "" && toolUseID != ""
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	var ownedExploration int64
	if err := tx.QueryRowContext(ctx, `SELECT exploration_id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&ownedExploration); err != nil {
		return false, err
	}
	if ownedExploration != explorationID {
		return false, ErrChatGPTPlanActionReconciliation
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
      AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_retry_attempts ra WHERE ra.task_id=a.task_id AND ra.original_intent_id=a.intent_id)
  )
ON CONFLICT(task_id,intent_id) DO NOTHING`, taskID, explorationID, intentID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		if linked {
			link, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_tool_calls SET dispatched=true
WHERE task_id=$1 AND session_id=$2 AND tool_use_id=$3 AND state='executing' AND intent_id=$4 AND NOT dispatched
 AND response_id=(SELECT id FROM chatgpt_plan_model_responses WHERE task_id=$1 AND session_id=$2 AND state='open')`, taskID, sessionID, toolUseID, intentID)
			if err != nil {
				return false, err
			}
			if m, err := link.RowsAffected(); err != nil || m != 1 {
				if err == nil {
					err = ErrChatGPTPlanActionReconciliation
				}
				return false, err
			}
		}
		return false, tx.Commit()
	}
	if !linked {
		return false, ErrChatGPTPlanActionReconciliation
	}
	var ok bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM chatgpt_plan_sandbox_dispatches j
 JOIN tasks t ON t.id=j.task_id
 JOIN exploration_nodes n ON n.id=j.intent_id AND n.exploration_id=t.exploration_id
 JOIN chatgpt_plan_tool_calls c ON c.task_id=j.task_id AND c.intent_id=j.intent_id
 JOIN chatgpt_plan_model_responses r ON r.id=c.response_id AND r.state='open'
 WHERE j.task_id=$1 AND t.exploration_id=$2 AND j.intent_id=$3 AND n.kind='intent' AND n.state='running'
 AND c.session_id=$4 AND c.tool_use_id=$5 AND c.dispatched AND c.state='executing' AND c.attempts>1
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_recovery_holds WHERE task_id=t.id)
 AND `+planAuthorizationCurrentSQL+`)`, taskID, explorationID, intentID, sessionID, toolUseID).Scan(&ok)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrChatGPTPlanActionReconciliation
	}
	return true, tx.Commit()
}

// ChatGPTPlanAdmission is the stored runner admission of a guarded action.
type ChatGPTPlanAdmission struct {
	ExecutionID   string
	RequestDigest string
}

// VerifyChatGPTPlanRunnerAdmission re-checks a stored admission at a recovery
// boundary with the conditions BindChatGPTPlanRunnerAdmission applied when it
// was written: the intent is running, the task is not held, the consent that
// was snapshotted is the consent that is current now, and the session version
// is the caller's. It returns the stored execution id and request digest.
func (d *DB) VerifyChatGPTPlanRunnerAdmission(ctx context.Context, taskID, intentID, sessionVersion int64) (ChatGPTPlanAdmission, error) {
	var a ChatGPTPlanAdmission
	err := d.QueryRowContext(ctx, `SELECT r.execution_id::text,r.request_digest
 FROM chatgpt_plan_runner_admissions r
 JOIN chatgpt_plan_sandbox_dispatches j ON j.task_id=r.task_id AND j.intent_id=r.intent_id
 JOIN tasks t ON t.id=j.task_id
 JOIN exploration_nodes n ON n.id=j.intent_id AND n.exploration_id=t.exploration_id
 JOIN chatgpt_plan_run_authorizations a ON a.task_id=j.task_id
 JOIN chatgpt_plan_task_identity identity ON identity.task_id=a.task_id AND identity.run_id=a.run_id
 AND identity.actor_subject=a.actor_subject AND identity.account_id=a.account_id AND identity.profile_id=a.profile_id AND identity.model=a.model
 JOIN chatgpt_plan_credentials c ON c.id=a.account_id
 JOIN chatgpt_plan_model_profiles p ON p.id=a.profile_id
 WHERE r.task_id=$1 AND r.intent_id=$2 AND n.kind='intent' AND n.state='running'
 AND r.run_id=a.run_id AND r.actor_subject=a.actor_subject AND r.account_id=a.account_id AND r.profile_id=a.profile_id AND r.model=a.model
 AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=j.task_id)
 AND a.session_version=$3 AND a.revoked_at IS NULL AND a.expires_at>now() AND a.authorization_scope='synthetic_local_fixture'
 AND c.owner_subject=a.actor_subject AND c.token_type='Bearer' AND c.expires_at>now()
 AND c.access_token<>'' AND c.refresh_token<>''
 AND 'chatgpt.tokens.use.direct'=ANY(string_to_array(c.scopes,' ')) AND 'resource.invoke'=ANY(string_to_array(c.scopes,' '))
 AND p.account_id=a.account_id AND p.model=a.model AND p.credential_type='chatgpt_plan_oauth'`, taskID, intentID, sessionVersion).Scan(&a.ExecutionID, &a.RequestDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrChatGPTPlanActionReconciliation
	}
	return a, err
}

// ChatGPTPlanStoredAdmission reads an admission without judging it. Recovery
// uses it to ask the runner about an execution; it authorises nothing.
func (d *DB) ChatGPTPlanStoredAdmission(ctx context.Context, taskID, intentID int64) (ChatGPTPlanAdmission, bool, error) {
	var a ChatGPTPlanAdmission
	err := d.QueryRowContext(ctx, `SELECT execution_id::text,request_digest FROM chatgpt_plan_runner_admissions WHERE task_id=$1 AND intent_id=$2`, taskID, intentID).Scan(&a.ExecutionID, &a.RequestDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

// ChatGPTPlanExecutionSessionRecorded reports whether the capture session of
// an execution is already stored.
func (d *DB) ChatGPTPlanExecutionSessionRecorded(ctx context.Context, executionID string) (bool, error) {
	id, err := uuid.Parse(executionID)
	if err != nil {
		return false, ErrChatGPTPlanLineage
	}
	var ok bool
	err = d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_execution_sessions WHERE execution_id=$1)`, id).Scan(&ok)
	return ok, err
}

// ChatGPTPlanDispatchedCall is a guarded action as recovery sees it: the tool
// call that requested it and the action-journal row it wrote.
type ChatGPTPlanDispatchedCall struct {
	SessionID string
	Call      ChatGPTPlanToolCall
}

// UnlinkedChatGPTPlanDispatches counts action-journal rows of a task that no
// stored tool call accounts for. Such an action cannot be reconciled.
func (d *DB) UnlinkedChatGPTPlanDispatches(ctx context.Context, taskID int64) (int, error) {
	var n int
	err := d.QueryRowContext(ctx, `SELECT count(*) FROM chatgpt_plan_sandbox_dispatches j
 JOIN exploration_nodes node ON node.id=j.intent_id
 WHERE j.task_id=$1 AND node.state<>'done'
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_tool_calls c WHERE c.task_id=j.task_id AND c.intent_id=j.intent_id AND c.dispatched)`, taskID).Scan(&n)
	return n, err
}

// ChatGPTPlanTaskClaim is exclusive ownership of a guarded task by this panel
// process. The PostgreSQL session that holds the advisory lock lives on conn;
// losing the connection loses the claim.
type ChatGPTPlanTaskClaim struct {
	ID             int64
	TaskID         int64
	RunID          uuid.UUID
	Actor          string
	SessionVersion int64
	Instance       uuid.UUID

	d    *DB
	key  int64
	mu   sync.Mutex
	conn *sql.Conn
}

func planTaskClaimKey(taskID int64) (int64, bool) {
	if taskID <= 0 || taskID > 0xffffffff {
		return 0, false
	}
	return int64(0x50313745)<<32 | taskID, true
}

// ClaimChatGPTPlanTask takes exclusive ownership of a guarded task for this
// process, on the authority of the task's owner and current consent. A second
// process, or a second attempt in this one, gets ErrChatGPTPlanTaskClaimed.
// The lock is tried, never waited for.
func (d *DB) ClaimChatGPTPlanTask(ctx context.Context, taskID int64, runID uuid.UUID, actor string, sessionVersion int64, instance uuid.UUID, kind string) (*ChatGPTPlanTaskClaim, error) {
	key, ok := planTaskClaimKey(taskID)
	if !ok || runID == uuid.Nil || actor == "" || instance == uuid.Nil || (kind != "start" && kind != "resume") {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	if _, err := d.ResolveChatGPTPlanTaskRun(ctx, runID, taskID, actor, sessionVersion); err != nil {
		return nil, err
	}
	conn, err := d.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil {
		conn.Close()
		return nil, err
	}
	if !locked {
		conn.Close()
		return nil, ErrChatGPTPlanTaskClaimed
	}
	c := &ChatGPTPlanTaskClaim{TaskID: taskID, RunID: runID, Actor: actor, SessionVersion: sessionVersion, Instance: instance, d: d, key: key, conn: conn}
	// Consent is read again on the locked session, so a revocation that raced
	// the first check cannot slip between the check and the claim.
	err = conn.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_resume_claims(task_id,instance,backend_pid,actor_subject,session_version,run_id,kind)
SELECT t.id,$2,pg_backend_pid(),$3,$4,$5,$6 FROM tasks t
JOIN chatgpt_plan_run_authorizations a ON a.task_id=t.id AND a.run_id=$5 AND a.actor_subject=$3 AND a.session_version=$4
WHERE t.id=$1 AND a.revoked_at IS NULL AND a.expires_at>now() AND `+planAuthorizationCurrentSQL+`
RETURNING id`, taskID, instance, actor, sessionVersion, runID, kind).Scan(&c.ID)
	if err != nil {
		c.Release()
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrChatGPTPlanRunUnauthorized
		}
		return nil, err
	}
	return c, nil
}

// Alive reports whether this process still holds the claim. It fails when the
// claim was released or its database session is gone.
func (c *ChatGPTPlanTaskClaim) Alive(ctx context.Context) error {
	if c == nil {
		return ErrChatGPTPlanTaskClaimed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return ErrChatGPTPlanTaskClaimed
	}
	var held bool
	err := c.conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid() AND granted
 AND ((classid::bigint<<32) | objid::bigint)=$1)`, c.key).Scan(&held)
	if err != nil {
		return err
	}
	if !held {
		return ErrChatGPTPlanTaskClaimed
	}
	return nil
}

// Decide records what recovery concluded under this claim. An outcome is
// written once per row, so a later attempt by the same process, for example
// after the runner came back, is recorded as a further row of the same claim.
func (c *ChatGPTPlanTaskClaim) Decide(ctx context.Context, outcome, detail string) error {
	res, err := c.d.ExecContext(ctx, `UPDATE chatgpt_plan_resume_claims SET outcome=$2, detail=$3, decided_at=now() WHERE id=$1 AND outcome=''`, c.ID, outcome, detail)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	_, err = c.d.ExecContext(ctx, `INSERT INTO chatgpt_plan_resume_claims(task_id,instance,backend_pid,actor_subject,session_version,run_id,kind,outcome,detail,decided_at)
SELECT task_id,instance,backend_pid,actor_subject,session_version,run_id,'resume',$2,$3,now() FROM chatgpt_plan_resume_claims WHERE id=$1`, c.ID, outcome, detail)
	return err
}

// ReleaseRecoveryHold lifts the restart hold of the claimed task. It does so
// only on the claim's own session, only while consent is current, and only
// when the database itself sees nothing unreconciled: no uncertain tool call
// that lacks an operator retry attempt, and no action-journal row that a
// stored tool call does not account for.
// Whether each accounted action may continue is decided by the caller from the
// runner's receipts before this is called.
func (c *ChatGPTPlanTaskClaim) ReleaseRecoveryHold(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return ErrChatGPTPlanTaskClaimed
	}
	tx, err := c.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var clear bool
	err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM chatgpt_plan_tool_calls u WHERE u.task_id=t.id AND u.state='uncertain' AND NOT `+planCallSupersededSQL+`)
 AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_sandbox_dispatches j JOIN exploration_nodes node ON node.id=j.intent_id
   WHERE j.task_id=t.id AND node.state<>'done'
   AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_tool_calls c WHERE c.task_id=j.task_id AND c.intent_id=j.intent_id AND c.dispatched))
 AND `+planAuthorizationCurrentSQL+`
 FROM tasks t WHERE t.id=$1 FOR UPDATE`, c.TaskID).Scan(&clear)
	if err != nil {
		return err
	}
	if !clear {
		return ErrChatGPTPlanActionReconciliation
	}
	// Intents an earlier process left claimed or parked are handed back to the
	// queue. This process owns the task exclusively, so no live worker holds them.
	if _, err := tx.ExecContext(ctx, `UPDATE exploration_nodes n SET state='open', blocked_reason=NULL, unclaim_token=NULL, completed_at=NULL
 FROM tasks t WHERE t.id=$1 AND n.exploration_id=t.exploration_id AND n.kind='intent'
 AND (n.state='running' OR (n.state='paused' AND n.blocked_reason='Sandbox action outcome uncertain after interruption; operator reconciliation required'))`, c.TaskID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chatgpt_plan_recovery_holds WHERE task_id=$1`, c.TaskID); err != nil {
		return err
	}
	return tx.Commit()
}

// Release gives the task up. It is safe to call more than once.
func (c *ChatGPTPlanTaskClaim) Release() {
	if c == nil {
		return
	}
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn == nil {
		return
	}
	ctx := context.Background()
	if c.ID != 0 {
		_, _ = conn.ExecContext(ctx, `UPDATE chatgpt_plan_resume_claims SET released_at=now() WHERE task_id=$1 AND instance=$2 AND released_at IS NULL`, c.TaskID, c.Instance)
	}
	_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, c.key)
	_ = conn.Close()
}

// ChatGPTPlanCallApproval finds the approval request a suspended tool call
// already raised, so a restarted call waits on, or proceeds from, that request
// instead of raising a second one. The request must belong to this very call:
// same task, tool, tool-use id and argument digest, exactly correlated, and
// created after the stored response that is still open in this conversation.
// A later response that repeats a tool-use id therefore never inherits an
// earlier approval. More than one match is an error.
// Only a request counts: a row that the target gate, a rule or the model judge
// wrote already decided (the scope-grant record of the same call, for one) is
// an audit record of that automatic decision, never the answer to an ask.
func (d *DB) ChatGPTPlanCallApproval(ctx context.Context, taskID int64, sessionID, toolUseID, toolName, inputDigest string) (id int64, runID string, found bool, err error) {
	if taskID <= 0 || sessionID == "" || toolUseID == "" || toolName == "" || inputDigest == "" {
		return 0, "", false, nil
	}
	rows, err := d.QueryContext(ctx, `SELECT p.id, COALESCE(p.audit->>'run_id','') FROM intercept_pending p
 JOIN chatgpt_plan_tool_calls c ON c.task_id=$1 AND c.session_id=$2 AND c.tool_use_id=$3
 JOIN chatgpt_plan_model_responses r ON r.id=c.response_id AND r.state='open'
 WHERE p.task_id=($1::bigint)::text AND p.tool_name=$4 AND p.audit->>'tool_use_id'=$3
 AND p.audit->>'correlation'='exact' AND p.audit->>'input_digest'=$5 AND p.created_at>=r.created_at
 AND (c.state IN ('received','executing')
      OR (c.state='completed' AND p.status='allowed' AND COALESCE(p.decided_by,'') NOT IN ('system','rule','model')))
 AND (p.status='pending' OR COALESCE(p.decided_by,'') NOT IN ('system','rule','model'))
 ORDER BY p.id LIMIT 2`, taskID, sessionID, toolUseID, toolName, inputDigest)
	if err != nil {
		return 0, "", false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if err := rows.Scan(&id, &runID); err != nil {
			return 0, "", false, err
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, "", false, err
	}
	if n > 1 {
		return 0, "", false, ErrChatGPTPlanContinuation
	}
	return id, runID, n == 1, nil
}

// ChatGPTPlanAdmissionWithoutSession is an admitted execution whose capture
// session was never stored.
type ChatGPTPlanAdmissionWithoutSession struct {
	IntentID      int64
	ExecutionID   string
	RequestDigest string
}

// ChatGPTPlanAdmissionsWithoutSession lists admitted executions of a task that
// have no stored capture session.
func (d *DB) ChatGPTPlanAdmissionsWithoutSession(ctx context.Context, taskID int64) ([]ChatGPTPlanAdmissionWithoutSession, error) {
	rows, err := d.QueryContext(ctx, `SELECT a.intent_id,a.execution_id::text,a.request_digest FROM chatgpt_plan_runner_admissions a
 WHERE a.task_id=$1 AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_execution_sessions s WHERE s.execution_id=a.execution_id)
 ORDER BY a.intent_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatGPTPlanAdmissionWithoutSession
	for rows.Next() {
		var a ChatGPTPlanAdmissionWithoutSession
		if err := rows.Scan(&a.IntentID, &a.ExecutionID, &a.RequestDigest); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ChatGPTPlanTaskHasClaims reports whether any panel process has owned the task.
func (d *DB) ChatGPTPlanTaskHasClaims(ctx context.Context, taskID int64) (bool, error) {
	var ok bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_resume_claims WHERE task_id=$1)`, taskID).Scan(&ok)
	return ok, err
}

// SettleUnenteredChatGPTPlanToolCall closes a stored call that the agent loop
// answered without ever entering its tool body: a hook, an approval denial or
// a permission check refused it. The conversation already holds that answer;
// the journal records that the call did not run.
func (d *DB) SettleUnenteredChatGPTPlanToolCall(ctx context.Context, taskID int64, sessionID, toolUseID string) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	const open = `(SELECT id FROM chatgpt_plan_model_responses WHERE task_id=$1 AND session_id=$2 AND state='open')`
	res, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_tool_calls SET state='executing'
WHERE task_id=$1 AND session_id=$2 AND tool_use_id=$3 AND state='received' AND response_id=`+open, taskID, sessionID, toolUseID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err == nil {
			err = ErrChatGPTPlanContinuation
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chatgpt_plan_tool_calls SET state='completed', result_is_error=true, reason='not run: refused before the tool body was entered',
 result='{"content":[{"type":"text","text":"not run: refused before the tool body was entered"}],"is_error":true}'::jsonb
WHERE task_id=$1 AND session_id=$2 AND tool_use_id=$3 AND state='executing' AND response_id=`+open, taskID, sessionID, toolUseID); err != nil {
		return err
	}
	return tx.Commit()
}

// ChatGPTPlanTaskOwnedByLiveProcess reports whether some live database session
// holds the task's exclusive claim. A panel that starts while another panel is
// running the task must leave the task alone.
func (d *DB) ChatGPTPlanTaskOwnedByLiveProcess(ctx context.Context, taskID int64) (bool, error) {
	key, ok := planTaskClaimKey(taskID)
	if !ok {
		return false, nil
	}
	var held bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND granted
 AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND ((classid::bigint<<32) | objid::bigint)=$1)`, key).Scan(&held)
	return held, err
}

// planIntentResumableSQL is true for an intent of exploration_nodes whose
// guarded sandbox dispatch belongs to a journaled tool call of a task that a
// live panel process owns exclusively, that carries no recovery hold and no
// call of uncertain outcome (other than one an operator retry superseded). Only such an intent may be claimed again after its
// dispatch: the worker then re-enters the stored tool call, which reconciles the
// dispatch with the runner receipt instead of issuing a new one. Every other
// dispatched intent stays unclaimable, and so does an intent whose action an
// operator retry superseded: that action continues only as its retry attempt.
const planIntentResumableSQL = `EXISTS (SELECT 1 FROM chatgpt_plan_sandbox_dispatches j WHERE j.intent_id=exploration_nodes.id
 AND EXISTS (SELECT 1 FROM chatgpt_plan_tool_calls c WHERE c.task_id=j.task_id AND c.intent_id=j.intent_id AND c.dispatched)
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_tool_calls u WHERE u.task_id=j.task_id AND u.state='uncertain' AND NOT ` + planCallSupersededSQL + `)
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_retry_attempts ra WHERE ra.task_id=j.task_id AND ra.original_intent_id=j.intent_id)
 AND NOT EXISTS (SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=j.task_id)
 AND EXISTS (SELECT 1 FROM pg_locks l WHERE l.locktype='advisory' AND l.granted
   AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
   AND ((l.classid::bigint<<32) | l.objid::bigint)=((1345402693::bigint<<32) | j.task_id)))`

// ChatGPTPlanCallApprovalUnrefused reports whether a stored tool call of a
// guarded task has an approval request that is not a refusal: one that nobody
// has decided yet, or one that a person allowed. Decisions made by the system
// (a rule, a grant, a cancelled wait) are not counted, as in
// ChatGPTPlanCallApproval.
func (d *DB) ChatGPTPlanCallApprovalUnrefused(ctx context.Context, taskID int64, toolUseID string) (bool, error) {
	if taskID <= 0 || toolUseID == "" {
		return false, nil
	}
	var open bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM intercept_pending
 WHERE task_id=($1::bigint)::text AND audit->>'tool_use_id'=$2 AND audit->>'correlation'='exact'
 AND (status='pending' OR (status='allowed' AND COALESCE(decided_by,'') NOT IN ('system','rule','model'))))`, taskID, toolUseID).Scan(&open)
	return open, err
}
