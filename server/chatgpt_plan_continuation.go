package server

import (
	"context"
	"errors"
	"fmt"
	"github.com/Autumn-27/artex/faultpoint"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/google/uuid"
)

// planOwnership is this process's exclusive ownership of one guarded task and
// the continuation journal that goes with it.
type planOwnership struct {
	claim *db.ChatGPTPlanTaskClaim
	cont  *agent.Continuation
	// resumeAdmitted is set only for the duration of the admission call that
	// follows a successful reconciliation in this process.
	resumeAdmitted bool
	// provider is set once this process has handed the task its guarded Plan
	// provider wrapped in the continuation journal. Without it the task cannot
	// be continued here: no other provider may stand in for it.
	provider bool
}

type planOwnerships struct {
	mu       sync.Mutex
	instance uuid.UUID
	tasks    map[int64]*planOwnership
	// foreign lists guarded tasks that another live panel process owned when
	// this one started. This process never started their loops.
	foreign map[string]bool
	// decide serialises operator resume and retry decisions in this process.
	decide sync.Mutex
}

func (p *planOwnerships) get(taskID int64) *planOwnership {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tasks[taskID]
}

// planInstance identifies this panel process in continuation records.
func (s *Server) planInstance() uuid.UUID {
	s.planOwned.mu.Lock()
	defer s.planOwned.mu.Unlock()
	if s.planOwned.instance == uuid.Nil {
		s.planOwned.instance = uuid.New()
	}
	return s.planOwned.instance
}

// ownGuardedPlanTask takes exclusive ownership of a guarded task for this
// process on the authority of the authenticated owner. A second panel process,
// or a recovery worker in another process, is refused for as long as this one
// lives. Ownership alone runs nothing: a task held by a restart stays held
// until resumeGuardedPlanTask has reconciled it.
func (s *Server) ownGuardedPlanTask(ctx context.Context, runID uuid.UUID, taskID int64, actor string, version int64) (*planOwnership, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, db.ErrChatGPTPlanRunUnauthorized
	}
	pg := s.m.pg
	instance := s.planInstance()
	s.planOwned.mu.Lock()
	defer s.planOwned.mu.Unlock()
	if own := s.planOwned.tasks[taskID]; own != nil {
		if own.claim.RunID != runID || own.claim.Actor != actor || own.claim.SessionVersion != version {
			return nil, db.ErrChatGPTPlanRunUnauthorized
		}
		if err := own.claim.Alive(ctx); err == nil {
			return own, nil
		}
		own.claim.Release()
		delete(s.planOwned.tasks, taskID)
	}
	kind := "start"
	if before, err := pg.ChatGPTPlanTaskHasClaims(ctx, taskID); err != nil {
		return nil, err
	} else if before {
		kind = "resume"
	}
	claim, err := pg.ClaimChatGPTPlanTask(ctx, taskID, runID, actor, version, instance, kind)
	if err != nil {
		return nil, err
	}
	own := &planOwnership{claim: claim}
	own.cont = &agent.Continuation{
		TaskID: taskID, Instance: instance, DB: pg, Claim: claim,
		ReplaySafe: s.planToolReplaySafe,
		Block: func(intentID int64, toolUseID, executionID, classification, reason string) {
			s.blockGuardedPlanTask(taskID, intentID, toolUseID, executionID, classification, reason)
		},
	}
	if s.planOwned.tasks == nil {
		s.planOwned.tasks = map[int64]*planOwnership{}
	}
	s.planOwned.tasks[taskID] = own
	return own, nil
}

// releasePlanOwnerships gives up every guarded task at shutdown.
func (s *Server) releasePlanOwnerships() {
	s.planOwned.mu.Lock()
	owned := s.planOwned.tasks
	s.planOwned.tasks = nil
	s.planOwned.mu.Unlock()
	for _, own := range owned {
		own.claim.Release()
	}
}

// planContinuationFor is the engine's lookup: the continuation of a guarded
// task this process owns, or nil.
func (s *Server) planContinuationFor(taskID string) *agent.Continuation {
	tid, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil {
		return nil
	}
	if own := s.planOwned.get(tid); own != nil {
		return own.cont
	}
	return nil
}

// planReplaySafeTools are tools whose body may be entered again after an
// earlier process entered it and recorded no result, provided no action-journal
// row was written for the call. Each one either only reads, or acts only
// through the sandbox dispatch (which has its own journal and receipt).
// Everything else is treated as possibly having written. The set is derived
// from the admission table in chatgpt_plan_tools.go.
var planReplaySafeTools = func() map[string]bool {
	out := map[string]bool{}
	for name, class := range planGuardedTools {
		if class == planToolRead || class == planToolSandbox {
			out[name] = true
		}
	}
	return out
}()

func (s *Server) planToolReplaySafe(name string) bool {
	if planReplaySafeTools[name] {
		return true
	}
	s.planOwned.mu.Lock()
	defer s.planOwned.mu.Unlock()
	return s.planReplaySafeExtra[name]
}

// blockGuardedPlanTask records why a guarded task cannot continue, holds it and
// pauses it. Nothing is retried.
func (s *Server) blockGuardedPlanTask(taskID, intentID int64, toolUseID, executionID, classification, reason string) {
	pg := s.m.pg
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pg.RecordChatGPTPlanRecoveryBlock(ctx, taskID, intentID, toolUseID, executionID, classification, reason); err != nil {
		log.Printf("[plan] task %d: recovery block not recorded: %v", taskID, err)
	}
	if err := pg.HoldChatGPTPlanTask(ctx, taskID); err != nil {
		log.Printf("[plan] task %d: hold not recorded: %v", taskID, err)
	}
	id := strconv.FormatInt(taskID, 10)
	log.Printf("[plan] task %s held (%s): %s", id, classification, reason)
	s.engine.Pause(id, agent.AbortPlanGuardHold)
	if err := s.m.SetTaskPaused(id, true); err != nil {
		log.Printf("[plan] task %s: pause not persisted: %v", id, err)
	}
	if t, ok := s.m.Task(id); ok && t.Store != nil {
		_, _ = t.Store.AppendActivity(db.Activity{Kind: "system", IsError: true,
			Summary: "Guarded action held, not retried: " + reason})
	}
}

// PlanActionClass is what recovery established about one guarded action.
type PlanActionClass string

const (
	// PlanActionNotStarted: no execution began. The original call may run once.
	PlanActionNotStarted PlanActionClass = "never_started"
	// PlanActionCompleted: the runner's receipt says the execution completed.
	// It is not run again.
	PlanActionCompleted PlanActionClass = "confirmed_completed"
	// PlanActionUncertain: the execution began and no completion is recorded,
	// or the records contradict each other. It is held and never run again.
	PlanActionUncertain PlanActionClass = "uncertain"
	// PlanActionUnavailable: the runner could not be asked. Nothing is decided.
	PlanActionUnavailable PlanActionClass = "unavailable"
	// PlanActionSuperseded: the call is uncertain and stays so, and an operator
	// authorised a retry attempt for it. The call itself is never run again;
	// the attempt is a separate call with its own verdict.
	PlanActionSuperseded PlanActionClass = "superseded_by_retry"
)

// PlanActionVerdict is one line of a reconciliation report.
type PlanActionVerdict struct {
	ResponseID  int64           `json:"response_id"`
	SessionID   string          `json:"session_id"`
	ToolUseID   string          `json:"tool_use_id"`
	Tool        string          `json:"tool"`
	IntentID    int64           `json:"intent_id"`
	CallState   string          `json:"call_state"`
	ExecutionID string          `json:"execution_id,omitempty"`
	Receipt     string          `json:"receipt_state,omitempty"`
	Class       PlanActionClass `json:"class"`
	Reason      string          `json:"reason,omitempty"`
	// SessionRestored is set when the capture session row was rebuilt from the
	// runner receipt during this reconciliation.
	SessionRestored bool `json:"session_restored,omitempty"`
	// RetryAttempt is the operator retry attempt that superseded the call.
	RetryAttempt int64 `json:"retry_attempt,omitempty"`
}

// PlanReconciliation is the outcome of reconciling a guarded task's suspended
// tool calls. Blocked lists every reason the task cannot continue.
type PlanReconciliation struct {
	TaskID   int64               `json:"task_id"`
	Verdicts []PlanActionVerdict `json:"verdicts"`
	Blocked  []string            `json:"blocked"`
}

func planActionKey(intentID int64) string { return fmt.Sprintf("plan-intent-%d", intentID) }

// classifyPlanExecution judges an admitted execution from the runner's receipt.
// The receipt must be the runner's answer for exactly this task, action key,
// execution id and admitted request; anything else is contradictory. A capture,
// a timestamp or an operator statement plays no part.
func classifyPlanExecution(taskID string, intentID int64, admission db.ChatGPTPlanAdmission, receipt sandbox.ExecutionReceipt, err error) (PlanActionClass, string) {
	if err != nil {
		if errors.Is(err, sandbox.ErrNotFound) {
			return PlanActionUncertain, "the runner has no receipt for the admitted execution"
		}
		return PlanActionUnavailable, "the runner receipt could not be read: " + err.Error()
	}
	if receipt.ID != admission.ExecutionID || receipt.TaskID != taskID || receipt.ActionKey != planActionKey(intentID) || receipt.RequestDigest != admission.RequestDigest {
		return PlanActionUncertain, "the runner receipt does not match the admitted execution"
	}
	switch receipt.State {
	case "reserved":
		return PlanActionNotStarted, ""
	case "completed":
		return PlanActionCompleted, ""
	case "started":
		return PlanActionUncertain, "the runner started the execution and recorded no completion"
	case "not_executed":
		return PlanActionUncertain, "the runner reservation was cancelled; the admitted execution can no longer run"
	}
	return PlanActionUncertain, "the runner receipt is in an unknown state " + strconv.Quote(receipt.State)
}

// restorePlanExecutionSession rebuilds the capture-session row of a completed
// execution from the runner's receipt when the panel stopped before storing
// it. The receipt has already been matched to the admission by
// classifyPlanExecution. The row is keyed by the admitted execution id and
// carries only what that execution's own receipt states, so it cannot attach
// another execution's captures; without a worker and proxy on the receipt
// there was no capture session and nothing is written.
func (s *Server) restorePlanExecutionSession(ctx context.Context, taskID, intentID int64, receipt sandbox.ExecutionReceipt) (bool, error) {
	pg := s.m.pg
	if recorded, err := pg.ChatGPTPlanExecutionSessionRecorded(ctx, receipt.ID); err != nil || recorded {
		return false, err
	}
	if receipt.State != "completed" || receipt.WorkerID == "" || receipt.ProxyID == "" {
		return false, nil
	}
	if err := pg.RecordChatGPTPlanExecutionSession(ctx, taskID, intentID, receipt.ID, receipt.WorkerID, receipt.ProxyID, receipt.CaptureExclusive, receipt.CaptureSealed); err != nil {
		return false, err
	}
	return true, nil
}

// reconcileGuardedPlanTask establishes, without contacting the model and
// without running anything, what happened to every tool call an earlier
// process left suspended. It may rebuild capture-session rows from runner
// receipts and may mark calls uncertain; it never releases a hold.
func (s *Server) reconcileGuardedPlanTask(ctx context.Context, taskID int64) (PlanReconciliation, error) {
	return s.planReconcile(ctx, taskID, true)
}

// planReconcile is reconcileGuardedPlanTask. With commit false it only
// observes: it writes nothing, so the operator's view can show what a resume
// would conclude without concluding it.
func (s *Server) planReconcile(ctx context.Context, taskID int64, commit bool) (PlanReconciliation, error) {
	pg := s.m.pg
	out := PlanReconciliation{TaskID: taskID}
	id := strconv.FormatInt(taskID, 10)
	runner, _ := s.sandboxClient.(durableSandboxClient)
	if n, err := pg.UnlinkedChatGPTPlanDispatches(ctx, taskID); err != nil {
		return out, err
	} else if n > 0 {
		out.Blocked = append(out.Blocked, fmt.Sprintf("%d action-journal row(s) have no stored tool call and cannot be reconciled", n))
	}
	// Completed executions whose session row was never stored, whatever the
	// state of the call that requested them.
	restored := map[string]bool{}
	missing, err := pg.ChatGPTPlanAdmissionsWithoutSession(ctx, taskID)
	if err != nil {
		return out, err
	}
	for _, a := range missing {
		if runner == nil || !commit {
			break
		}
		admission := db.ChatGPTPlanAdmission{ExecutionID: a.ExecutionID, RequestDigest: a.RequestDigest}
		receipt, rerr := runner.Execution(ctx, id, a.ExecutionID)
		if class, _ := classifyPlanExecution(id, a.IntentID, admission, receipt, rerr); class != PlanActionCompleted {
			continue
		}
		ok, err := s.restorePlanExecutionSession(ctx, taskID, a.IntentID, receipt)
		if err != nil {
			log.Printf("[plan] task %s intent %d: capture session not restored from receipt: %v", id, a.IntentID, err)
		}
		restored[a.ExecutionID] = ok
	}
	responses, err := pg.OpenChatGPTPlanModelResponses(ctx, taskID)
	if err != nil {
		return out, err
	}
	attempts, err := pg.ChatGPTPlanRetryAttempts(ctx, taskID)
	if err != nil {
		return out, err
	}
	superseded := func(responseID int64, toolUseID string) int64 {
		for _, a := range attempts {
			if a.OriginalResponseID == responseID && a.OriginalToolUseID == toolUseID {
				return a.ID
			}
		}
		return 0
	}
	for _, r := range responses {
		for _, c := range r.Calls {
			v := PlanActionVerdict{ResponseID: r.ID, SessionID: r.SessionID, ToolUseID: c.ToolUseID, Tool: c.ToolName, IntentID: c.IntentID, CallState: c.State}
			switch c.State {
			case db.PlanCallReceived:
				v.Class = PlanActionNotStarted
			case db.PlanCallCompleted:
				v.Class = PlanActionCompleted
			case db.PlanCallUncertain:
				v.Class, v.Reason = PlanActionUncertain, c.Reason
				if id := superseded(r.ID, c.ToolUseID); id != 0 {
					v.Class, v.RetryAttempt = PlanActionSuperseded, id
				}
			case db.PlanCallExecuting:
				switch {
				case !c.Dispatched && s.planToolReplaySafe(c.ToolName):
					v.Class = PlanActionNotStarted
				case !c.Dispatched:
					v.Class = PlanActionUncertain
					v.Reason = fmt.Sprintf("tool %s was entered and recorded no result; whether it changed ARTEX state is unknown", c.ToolName)
				default:
					admission, found, err := pg.ChatGPTPlanStoredAdmission(ctx, taskID, c.IntentID)
					if err != nil {
						return out, err
					}
					if !found {
						// The journal row exists but no execution was ever
						// admitted, so none can have started.
						v.Class = PlanActionNotStarted
						break
					}
					v.ExecutionID = admission.ExecutionID
					if runner == nil {
						v.Class, v.Reason = PlanActionUnavailable, "no durable runner client is configured"
						break
					}
					receipt, rerr := runner.Execution(ctx, id, admission.ExecutionID)
					v.Receipt = receipt.State
					v.Class, v.Reason = classifyPlanExecution(id, c.IntentID, admission, receipt, rerr)
					v.SessionRestored = restored[admission.ExecutionID]
				}
				if v.Class == PlanActionUncertain && commit {
					if err := pg.MarkChatGPTPlanToolCallUncertain(ctx, taskID, r.SessionID, c.ToolUseID, v.Reason); err != nil {
						return out, err
					}
					if err := pg.RecordChatGPTPlanRecoveryBlock(ctx, taskID, c.IntentID, c.ToolUseID, v.ExecutionID, "uncertain", v.Reason); err != nil {
						return out, err
					}
				}
			}
			if v.Class == PlanActionUncertain || v.Class == PlanActionUnavailable {
				out.Blocked = append(out.Blocked, fmt.Sprintf("%s %s: %s", c.ToolName, c.ToolUseID, v.Reason))
			}
			out.Verdicts = append(out.Verdicts, v)
		}
	}
	return out, nil
}

// resumeGuardedPlanTask continues a guarded task after a panel restart. It is
// reached from the operator's resume decision (chatgptPlanOperatorResume) and
// from the local fixture.
//
// The caller must be the task's authenticated owner with current consent. This
// process must own the task exclusively. Every suspended tool call is
// reconciled first; if the outcome of any external action cannot be
// established, the task stays held and the exact reason is recorded. Only then
// is the restart hold lifted and the task handed back to the engine, where the
// stored model response is replayed through the ordinary approval, scope,
// journal and admission gates. Nothing here executes an action or asks the
// model anything.
func (s *Server) resumeGuardedPlanTask(r *http.Request, runID uuid.UUID, taskID int64) (PlanReconciliation, error) {
	actor := s.approver(r)
	if actor == "" || s.m == nil || s.m.pg == nil || !s.sessionOK(extractToken(r)) {
		return PlanReconciliation{TaskID: taskID}, db.ErrChatGPTPlanRunUnauthorized
	}
	ctx := r.Context()
	own, err := s.ownGuardedPlanTask(ctx, runID, taskID, actor, s.pwdVersion.Load())
	if err != nil {
		return PlanReconciliation{TaskID: taskID}, err
	}
	faultpoint.Hit(faultpoint.PlanResumeClaimed, strconv.FormatInt(taskID, 10))
	s.planOwned.mu.Lock()
	bound := own.provider
	s.planOwned.mu.Unlock()
	if !bound {
		// Releasing the hold here would hand the task to whatever provider this
		// process runs tasks with. There is no fallback provider for a guarded task.
		return PlanReconciliation{TaskID: taskID}, fmt.Errorf("%w: this panel process has no guarded Plan provider for the task", db.ErrChatGPTPlanActionReconciliation)
	}
	t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok {
		return PlanReconciliation{TaskID: taskID}, fmt.Errorf("task not found")
	}
	// Reconciliation judges calls that no live worker is running. A task that
	// is not paused in this process may be in the middle of one.
	if !t.lifecycleSnapshot().Paused || !s.engine.IsPaused(t.ID) {
		return PlanReconciliation{TaskID: taskID}, fmt.Errorf("%w: task is not paused", db.ErrChatGPTPlanActionReconciliation)
	}
	report, err := s.reconcileGuardedPlanTask(ctx, taskID)
	if err != nil {
		return report, err
	}
	if len(report.Blocked) > 0 {
		_ = own.claim.Decide(ctx, "blocked", strings.Join(report.Blocked, "; "))
		return report, db.ErrChatGPTPlanActionReconciliation
	}
	if err := own.claim.ReleaseRecoveryHold(ctx); err != nil {
		_ = own.claim.Decide(ctx, "blocked", "hold not released: "+err.Error())
		return report, err
	}
	faultpoint.Hit(faultpoint.PlanResumeHoldReleased, strconv.FormatInt(taskID, 10))
	s.planOwned.mu.Lock()
	own.resumeAdmitted = true
	s.planOwned.mu.Unlock()
	defer func() {
		s.planOwned.mu.Lock()
		own.resumeAdmitted = false
		s.planOwned.mu.Unlock()
	}()
	if _, err := s.applyTaskControlWithCause(t, "resume", nil); err != nil {
		// The hold is gone but the task did not start; put the hold back.
		_ = s.m.pg.HoldChatGPTPlanTask(context.WithoutCancel(ctx), taskID)
		_ = own.claim.Decide(ctx, "blocked", "task not admitted: "+err.Error())
		return report, err
	}
	_ = own.claim.Decide(ctx, "resumed", fmt.Sprintf("%d suspended tool call(s) reconciled", len(report.Verdicts)))
	return report, nil
}

// planResumeAdmitted reports whether the admission in progress for taskID
// follows a successful reconciliation by this process.
func (s *Server) planResumeAdmitted(taskID int64) bool {
	s.planOwned.mu.Lock()
	defer s.planOwned.mu.Unlock()
	own := s.planOwned.tasks[taskID]
	return own != nil && own.resumeAdmitted
}

// planOwnedElsewhere reports whether another live panel process owned the
// guarded task when this process started. Such a task is never admitted here.
func (s *Server) planOwnedElsewhere(taskID string) bool {
	s.planOwned.mu.Lock()
	defer s.planOwned.mu.Unlock()
	return s.planOwned.foreign[taskID]
}
