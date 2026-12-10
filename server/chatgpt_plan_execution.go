package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/faultpoint"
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
	key := planActionKey(run.IntentID)
	digest, err := sandbox.ExecRequestDigest(req)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	// A call whose journal row was written by an earlier panel process never
	// takes the fresh path below while an admission for it exists.
	if call := agent.ContinuationCallFrom(ctx); call != nil && call.Resumed {
		admission, found, err := pg.ChatGPTPlanStoredAdmission(ctx, tid, run.IntentID)
		if err != nil {
			call.Block("", "unavailable", "the stored admission could not be read: "+err.Error())
			return sandbox.ExecResponse{}, err
		}
		if found {
			return e.resumeGuardedDispatch(ctx, pg, client, tid, taskID, run, req, digest, admission, call)
		}
		// No execution was admitted before the restart, so none started. The
		// runner's reservation for this action key, if one was made, is returned
		// again by ReserveExecution and must still be unstarted.
	}
	receipt, err := client.ReserveExecution(ctx, taskID, key, req)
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
	faultpoint.Hit(faultpoint.PlanAdmitted, taskID)
	resp, err := client.StartExecution(ctx, taskID, receipt.ID, req)
	if err != nil {
		return resp, err
	}
	faultpoint.Hit(faultpoint.PlanExecutionReturned, taskID)
	e.recordExecutionSession(pg, tid, run.IntentID, receipt.ID, resp.CaptureSession)
	return resp, nil
}

// ErrPlanActionAlreadyCompleted is what a tool is told when the action it asks
// for already ran to completion before a panel restart. The action is not run
// again. The runner keeps no output, so there is none to return.
var ErrPlanActionAlreadyCompleted = errors.New("this action already ran to completion before the panel restarted; it was NOT run again and its output was not retained. Do not repeat it: inspect the traffic recorded for this task instead")

// resumeGuardedDispatch handles a guarded action that an earlier panel process
// admitted. What it does is decided by the runner's receipt for the admitted
// execution and by nothing else:
//
//	reserved   the execution never started; it is started now, once, under the
//	           runner's own single-start fence, after consent, hold, scope and
//	           request digest have been checked again;
//	completed  it is not run again; the capture session is rebuilt from the
//	           receipt if the earlier process did not store it;
//	otherwise  the outcome cannot be established; the call is marked uncertain
//	           and the task is held. Nothing is retried.
func (e *Engine) resumeGuardedDispatch(ctx context.Context, pg *db.DB, client durableSandboxClient, tid int64, taskID string, run agent.RunInfo, req sandbox.ExecRequest, digest string, stored db.ChatGPTPlanAdmission, call *agent.ContinuationCall) (sandbox.ExecResponse, error) {
	fail := func(executionID, classification, reason string) (sandbox.ExecResponse, error) {
		call.Block(executionID, classification, reason)
		return sandbox.ExecResponse{}, fmt.Errorf("%w: %s", db.ErrChatGPTPlanActionReconciliation, reason)
	}
	admission, err := pg.VerifyChatGPTPlanRunnerAdmission(ctx, tid, run.IntentID, e.guardedSessionVersion())
	if err != nil {
		return fail(stored.ExecutionID, "unavailable", "consent, session, hold or intent state no longer permits the admitted execution")
	}
	if admission.ExecutionID != stored.ExecutionID || admission.RequestDigest != digest {
		return fail(stored.ExecutionID, "uncertain", "the resumed request differs from the admitted request (arguments or scope changed)")
	}
	receipt, rerr := client.Execution(ctx, taskID, admission.ExecutionID)
	class, reason := classifyPlanExecution(taskID, run.IntentID, admission, receipt, rerr)
	switch class {
	case PlanActionNotStarted:
		if bound, err := pg.BindChatGPTPlanActionCall(ctx, tid, run.IntentID, agent.SandboxToolUseFrom(ctx)); err != nil {
			log.Printf("[plan] task %s intent %d: tool call/approval lineage not recorded: %v", taskID, run.IntentID, err)
		} else if !bound {
			log.Printf("[plan] task %s intent %d: no single human approval matches this tool call; lineage stays incomplete", taskID, run.IntentID)
		}
		faultpoint.Hit(faultpoint.PlanAdmitted, taskID)
		resp, err := client.StartExecution(ctx, taskID, admission.ExecutionID, req)
		if err != nil {
			// The runner may have started it. Ask once more; only an unstarted
			// reservation leaves the call resumable.
			check, cerr := client.Execution(context.WithoutCancel(ctx), taskID, admission.ExecutionID)
			if cerr == nil && check.ID == admission.ExecutionID && check.State == "reserved" {
				return fail(admission.ExecutionID, "unavailable", "the runner did not start the execution: "+err.Error())
			}
			return fail(admission.ExecutionID, "uncertain", "starting the admitted execution failed and the runner does not show it unstarted: "+err.Error())
		}
		faultpoint.Hit(faultpoint.PlanExecutionReturned, taskID)
		e.recordExecutionSession(pg, tid, run.IntentID, admission.ExecutionID, resp.CaptureSession)
		return resp, nil
	case PlanActionCompleted:
		if recorded, err := pg.ChatGPTPlanExecutionSessionRecorded(ctx, receipt.ID); err == nil && !recorded && receipt.WorkerID != "" && receipt.ProxyID != "" {
			if err := pg.RecordChatGPTPlanExecutionSession(ctx, tid, run.IntentID, receipt.ID, receipt.WorkerID, receipt.ProxyID, receipt.CaptureExclusive, receipt.CaptureSealed); err != nil {
				log.Printf("[plan] task %s intent %d: capture session not restored from receipt: %v", taskID, run.IntentID, err)
			}
		}
		return sandbox.ExecResponse{}, fmt.Errorf("%w (runner execution %s)", ErrPlanActionAlreadyCompleted, receipt.ID)
	case PlanActionUnavailable:
		return fail(admission.ExecutionID, "unavailable", reason)
	}
	return fail(admission.ExecutionID, "uncertain", reason)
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
