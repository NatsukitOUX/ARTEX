package db

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/google/uuid"
)

// ErrChatGPTPlanLineage reports a lineage record that could not be written
// because one of its parents is missing or disagrees. Nothing is stored, and
// the finding verification gate stays closed for the affected execution.
var ErrChatGPTPlanLineage = errors.New("guarded Plan execution lineage is missing or inconsistent")

// BindChatGPTPlanActionCall records which model tool call requested a guarded
// action and which human approval released it. toolUseID comes from the trusted
// tool context, never from tool arguments. The approval is looked up in the
// database: exactly one allowed, human-decided, exactly-correlated approval of
// this task must carry that tool-use id, otherwise nothing is recorded and
// false is returned. The dispatch journal row must already exist.
func (d *DB) BindChatGPTPlanActionCall(ctx context.Context, taskID, intentID int64, toolUseID string) (bool, error) {
	if taskID <= 0 || intentID <= 0 || toolUseID == "" || len(toolUseID) > 256 {
		return false, nil
	}
	return bindPlanActionCall(ctx, d, taskID, intentID, toolUseID)
}

func bindPlanActionCall(ctx context.Context, q planExecer, taskID, intentID int64, toolUseID string) (bool, error) {
	res, err := q.ExecContext(ctx, `WITH approvals AS (
 SELECT p.id, p.tool_name, p.audit->>'input_digest' AS digest, COALESCE(p.audit->>'approver','') AS approver
 FROM intercept_pending p
 WHERE p.task_id=($1::bigint)::text AND p.status='allowed' AND p.decided_by='human'
 AND p.audit->>'correlation'='exact' AND p.audit->>'tool_use_id'=$3
)
INSERT INTO chatgpt_plan_action_calls(task_id,intent_id,tool_use_id,tool_name,input_digest,approval_id,approver)
SELECT j.task_id,j.intent_id,$3,a.tool_name,a.digest,a.id,a.approver
FROM chatgpt_plan_sandbox_dispatches j CROSS JOIN approvals a
WHERE j.task_id=$1 AND j.intent_id=$2 AND (SELECT count(*) FROM approvals)=1
AND a.digest IS NOT NULL AND a.digest<>'' AND a.approver<>'' AND a.tool_name<>''
ON CONFLICT DO NOTHING`, taskID, intentID, toolUseID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordChatGPTPlanExecutionSession stores the runner's statement about the
// execution-exclusive proxy session of an admitted execution. Task and intent
// are taken from the admission. A repeated call must carry identical values.
func (d *DB) RecordChatGPTPlanExecutionSession(ctx context.Context, taskID, intentID int64, executionID, workerID, proxyID string, exclusive, sealed bool) error {
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil || workerID == "" || proxyID == "" {
		return ErrChatGPTPlanLineage
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_execution_sessions(execution_id,task_id,intent_id,worker_id,proxy_id,exclusive,sealed)
SELECT a.execution_id,a.task_id,a.intent_id,$4,$5,$6,$7 FROM chatgpt_plan_runner_admissions a
WHERE a.task_id=$1 AND a.intent_id=$2 AND a.execution_id=$3 ON CONFLICT DO NOTHING`, taskID, intentID, id, workerID, proxyID, exclusive, sealed); err != nil {
		return err
	}
	var same bool
	err = d.QueryRowContext(ctx, `SELECT task_id=$1 AND intent_id=$2 AND worker_id=$4 AND proxy_id=$5 AND exclusive=$6 AND sealed=$7
FROM chatgpt_plan_execution_sessions WHERE execution_id=$3`, taskID, intentID, id, workerID, proxyID, exclusive, sealed).Scan(&same)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !same {
		return ErrChatGPTPlanLineage
	}
	return err
}

// ChatGPTPlanExecutionCapture is the persisted exchange-to-execution edge.
type ChatGPTPlanExecutionCapture struct {
	ExchangeID  string
	ExecutionID string
	TaskID      int64
	IntentID    int64
	Digest      string
	Complete    bool
}

// RecordChatGPTPlanExecutionCapture links an exchange to the execution the
// authenticated runner resolved the delivering proxy's capability to. taskID
// and executionID must be the runner's values. The row is written only while
// the execution's session has not been sealed; an identical redelivery is
// accepted, anything else is refused.
func (d *DB) RecordChatGPTPlanExecutionCapture(ctx context.Context, taskID, executionID, exchangeID, digest string, complete bool) error {
	tid, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || tid <= 0 {
		return ErrChatGPTPlanLineage
	}
	id, err := uuid.Parse(executionID)
	if err != nil || id == uuid.Nil {
		return ErrChatGPTPlanLineage
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_execution_captures(exchange_id,execution_id,task_id,intent_id,payload_digest,complete)
SELECT $3,a.execution_id,a.task_id,a.intent_id,$4,$5 FROM chatgpt_plan_runner_admissions a
WHERE a.execution_id=$2 AND a.task_id=$1
AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_execution_sessions s WHERE s.execution_id=a.execution_id)
ON CONFLICT DO NOTHING`, tid, id, exchangeID, digest, complete); err != nil {
		return err
	}
	stored, found, err := d.ChatGPTPlanExecutionCapture(ctx, exchangeID)
	if err != nil {
		return err
	}
	if !found || stored.TaskID != tid || stored.ExecutionID != id.String() || stored.Digest != digest || stored.Complete != complete {
		return ErrChatGPTPlanLineage
	}
	return nil
}

func (d *DB) ChatGPTPlanExecutionCapture(ctx context.Context, exchangeID string) (ChatGPTPlanExecutionCapture, bool, error) {
	c := ChatGPTPlanExecutionCapture{ExchangeID: exchangeID}
	err := d.QueryRowContext(ctx, `SELECT execution_id::text,task_id,intent_id,payload_digest,complete
FROM chatgpt_plan_execution_captures WHERE exchange_id=$1`, exchangeID).Scan(&c.ExecutionID, &c.TaskID, &c.IntentID, &c.Digest, &c.Complete)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// FindingPlanLineageComplete runs the database verifier from migration 0038.
func (d *DB) FindingPlanLineageComplete(ctx context.Context, findingID int64) (bool, error) {
	var complete bool
	err := d.QueryRowContext(ctx, `SELECT chatgpt_plan_finding_lineage_complete($1)`, findingID).Scan(&complete)
	return complete, err
}

// FindingIsGuardedPlan reports whether the finding belongs to a guarded task or
// carries a hold from one, whatever its lineage.
func (d *DB) FindingIsGuardedPlan(ctx context.Context, findingID int64) (bool, error) {
	var guarded bool
	err := d.QueryRowContext(ctx, `SELECT chatgpt_plan_task_is_guarded(task_id)
 OR EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds WHERE finding_id=$1)
 FROM findings WHERE id=$1`, findingID).Scan(&guarded)
	return guarded, err
}
