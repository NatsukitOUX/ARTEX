package server

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
)

type durableSandboxClient interface {
	ReserveExecution(context.Context, string, string, sandbox.ExecRequest) (sandbox.ExecutionReceipt, error)
	StartExecution(context.Context, string, string, sandbox.ExecRequest) (sandbox.ExecResponse, error)
	Execution(context.Context, string, string) (sandbox.ExecutionReceipt, error)
}

func (e *Engine) dispatchGuardedSandbox(ctx context.Context, pg *db.DB, taskID string, run agent.RunInfo, req sandbox.ExecRequest) (sandbox.ExecResponse, error) {
	tid, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	guarded, err := pg.IsChatGPTPlanTask(ctx, tid)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	if e.sandboxClient == nil {
		return sandbox.ExecResponse{}, sandbox.ErrRunnerUnavailable
	}
	if !guarded {
		return e.sandboxClient.Exec(ctx, taskID, req)
	}
	client, ok := e.sandboxClient.(durableSandboxClient)
	if !ok || e.guardedSessionVersion == nil {
		return sandbox.ExecResponse{}, fmt.Errorf("%w: durable admission unsupported", db.ErrChatGPTPlanActionReconciliation)
	}
	if run.TaskID != tid || run.IntentID <= 0 {
		return sandbox.ExecResponse{}, db.ErrChatGPTPlanActionReconciliation
	}
	if err := sandbox.ValidateExecRequest(&req); err != nil {
		return sandbox.ExecResponse{}, err
	}
	key := fmt.Sprintf("plan-intent-%d", run.IntentID)
	receipt, err := client.ReserveExecution(ctx, taskID, key, req)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	digest, err := sandbox.ExecRequestDigest(req)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	if receipt.TaskID != taskID || receipt.ActionKey != key || receipt.State != "reserved" || receipt.RequestDigest != digest {
		return sandbox.ExecResponse{}, db.ErrChatGPTPlanActionReconciliation
	}
	if err := pg.BindChatGPTPlanRunnerAdmission(ctx, tid, run.IntentID, receipt.ID, digest, e.guardedSessionVersion()); err != nil {
		return sandbox.ExecResponse{}, err
	}
	// Tool call and approval edge. Best effort by design: an action without one
	// exactly-correlated human approval still runs under the existing controls,
	// but its captures can never complete a finding's lineage.
	if bound, err := pg.BindChatGPTPlanActionCall(ctx, tid, run.IntentID, agent.SandboxToolUseFrom(ctx)); err != nil {
		log.Printf("[plan] task %s intent %d: tool call/approval lineage not recorded: %v", taskID, run.IntentID, err)
	} else if !bound {
		log.Printf("[plan] task %s intent %d: no single human approval matches this tool call; lineage stays incomplete", taskID, run.IntentID)
	}
	resp, err := client.StartExecution(ctx, taskID, receipt.ID, req)
	if err != nil {
		return resp, err
	}
	e.recordExecutionSession(pg, tid, run.IntentID, receipt.ID, resp.CaptureSession)
	return resp, nil
}

// recordExecutionSession persists the runner's capture-session statement. The
// command has already run, so a failure here cannot undo it; it leaves the
// session unrecorded and every capture of the execution unverifiable.
func (e *Engine) recordExecutionSession(pg *db.DB, taskID, intentID int64, executionID string, session *sandbox.CaptureSession) {
	if session == nil {
		return
	}
	if session.ExecutionID != executionID {
		log.Printf("[plan] task %d intent %d: runner returned a capture session for another execution; ignored", taskID, intentID)
		return
	}
	saveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pg.RecordChatGPTPlanExecutionSession(saveCtx, taskID, intentID, executionID, session.WorkerID, session.ProxyID, session.Exclusive, session.Sealed); err != nil {
		log.Printf("[plan] task %d intent %d: capture session not recorded: %v", taskID, intentID, err)
	}
}
