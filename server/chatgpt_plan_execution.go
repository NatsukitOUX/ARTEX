package server

import (
	"context"
	"fmt"
	"strconv"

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
	return client.StartExecution(ctx, taskID, receipt.ID, req)
}
