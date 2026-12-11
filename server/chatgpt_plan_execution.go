package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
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
	// Every guarded dispatch belongs to one journaled tool call. Without it
	// nothing here can be recorded against a call, approved, resumed or retried,
	// so nothing is reserved or started and the task is held.
	call := agent.ContinuationCallFrom(ctx)
	if call == nil {
		return sandbox.ExecResponse{}, e.refuseUnjournaledPlanDispatch(tid, run.IntentID, agent.SandboxToolUseFrom(ctx))
	}
	// A live pilot task makes one GET to one approved target. That is decided
	// here, before anything is reserved with the runner, for every path below.
	pilot, err := pg.ChatGPTPlanPilotTaskOf(ctx, tid)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	if pilot != nil {
		if err := admitPlanPilotDispatch(ctx, pg, pilot, run, req, digest, call); err != nil {
			log.Printf("[plan-pilot] task %s intent %d: sandbox dispatch refused: %v", taskID, run.IntentID, err)
			return sandbox.ExecResponse{}, err
		}
	}
	// A call whose journal row was written by an earlier panel process never
	// takes the fresh path below while an admission for it exists.
	if call.Resumed {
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
	// An intent created by an operator retry runs under the retry gate, which
	// replaces the admission below with a stricter, transactional one.
	retry, err := pg.ChatGPTPlanRetryAttemptForIntent(ctx, tid, run.IntentID)
	if err != nil {
		return sandbox.ExecResponse{}, err
	}
	if retry != nil {
		return e.dispatchRetryAttempt(ctx, pg, client, tid, taskID, run, req, key, digest, retry, call)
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

// refuseUnjournaledPlanDispatch fails closed for a guarded sandbox dispatch
// that carries no journaled tool call: the reason is recorded and the task is
// held and paused. The runner is not contacted.
func (e *Engine) refuseUnjournaledPlanDispatch(taskID, intentID int64, toolUseID string) error {
	const reason = "a guarded sandbox dispatch arrived without a journaled tool call; nothing was reserved or started"
	if e.planBlock != nil {
		e.planBlock(taskID, intentID, toolUseID, "", "unavailable", reason)
	}
	return fmt.Errorf("%w: %s", db.ErrChatGPTPlanActionReconciliation, reason)
}

// dispatchRetryAttempt runs the first dispatch of an operator retry attempt.
// The attempt is a new intent, so it has its own action-journal row (already
// written), its own runner action key and therefore a new execution id; the
// original execution is only read, never started, cancelled or relabelled.
//
// Everything is checked again here, at the moment of execution, and any doubt
// blocks: the dispatching call must be the re-issued call; the sandbox request
// must be the one the original admission was given (command, limits and
// scope); the runner must still report the original execution exactly as it
// did when the operator authorised the retry; and the admission transaction
// requires current consent, the operator's unchanged login session, an
// unlapsed authorisation and one human approval of the re-issued call. A
// refused attempt holds the task; it leaves no started execution behind.
func (e *Engine) dispatchRetryAttempt(ctx context.Context, pg *db.DB, client durableSandboxClient, tid int64, taskID string, run agent.RunInfo, req sandbox.ExecRequest, key, digest string, attempt *db.ChatGPTPlanRetryAttempt, call *agent.ContinuationCall) (sandbox.ExecResponse, error) {
	if call == nil || attempt == nil {
		// Unreachable from dispatchGuardedSandbox; kept so that this gate can
		// never record a refusal through a call that does not exist.
		return sandbox.ExecResponse{}, e.refuseUnjournaledPlanDispatch(tid, run.IntentID, agent.SandboxToolUseFrom(ctx))
	}
	refuse := func(reason string) (sandbox.ExecResponse, error) {
		// "unavailable": the task is held and the reason recorded, and the
		// re-issued call is not marked uncertain, because nothing was started.
		call.Block("", "unavailable", fmt.Sprintf("retry attempt %d refused: %s", attempt.ID, reason))
		return sandbox.ExecResponse{}, fmt.Errorf("%w: %s", db.ErrChatGPTPlanRetryBlocked, reason)
	}
	toolUse := agent.SandboxToolUseFrom(ctx)
	switch {
	case call.ToolUseID != attempt.RetryToolUseID || toolUse != attempt.RetryToolUseID || call.IntentID != attempt.RetryIntentID || run.IntentID != attempt.RetryIntentID:
		return refuse("the dispatching call is not the re-issued call of the retry attempt")
	case attempt.ExecutionID != "":
		return refuse("the retry attempt already has an execution")
	case digest != attempt.RequestDigest:
		return refuse("the retried request differs from the originally admitted request (arguments or scope changed)")
	}
	original, err := client.Execution(ctx, taskID, attempt.OriginalExecutionID)
	if err != nil {
		return refuse("the runner receipt of the original execution could not be read: " + err.Error())
	}
	if original.ID != attempt.OriginalExecutionID || original.TaskID != taskID || original.ActionKey != planActionKey(attempt.OriginalIntentID) ||
		original.RequestDigest != attempt.RequestDigest || original.State != attempt.OriginalReceiptState {
		return refuse(fmt.Sprintf("the runner now reports the original execution as %q, not %q as when the retry was authorized", original.State, attempt.OriginalReceiptState))
	}
	receipt, err := client.ReserveExecution(ctx, taskID, key, req)
	if err != nil {
		return refuse("the runner did not reserve the new execution: " + err.Error())
	}
	if receipt.TaskID != taskID || receipt.ActionKey != key || receipt.State != "reserved" || receipt.RequestDigest != digest || receipt.ID == attempt.OriginalExecutionID {
		return refuse("the runner's reservation is not a new, unstarted execution of this request")
	}
	if err := pg.BindChatGPTPlanRetryAdmission(ctx, tid, run.IntentID, receipt.ID, digest, e.guardedSessionVersion(), toolUse); err != nil {
		// The reservation stays unstarted. Only this gate can start it, and the
		// same request reserves the same id if a later entry is permitted.
		if errors.Is(err, db.ErrChatGPTPlanRetryBlocked) {
			return refuse(strings.TrimPrefix(err.Error(), db.ErrChatGPTPlanRetryBlocked.Error()+": "))
		}
		return refuse("the retry admission could not be recorded: " + err.Error())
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
