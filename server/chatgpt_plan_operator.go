package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
)

// Operator recovery of a guarded ChatGPT Plan task.
//
// Three routes, all behind the ARTEX login and confined to the task's original
// owner:
//
//	GET  .../recovery         what is suspended, how recovery classifies it,
//	                          the runner receipts and the evidence held
//	POST .../recovery/resume  the operator's decision to continue a task whose
//	                          suspended calls are all safely continuable
//	POST .../recovery/retry   the operator's decision to retry one action whose
//	                          outcome is uncertain, as a new linked attempt
//
// Resume and retry are different decisions. Resume never runs an action whose
// outcome is unknown: it continues calls that provably never started and
// answers calls that provably completed. Retry never runs anything at all: it
// records the decision and creates the linked attempt, which then needs a
// resume decision and a fresh human approval before the runner sees it.
// Every decision, accepted or not, is recorded with the operator, the login
// session version and the justification.

// planRetryView is the retry side of one call in the recovery view.
type planRetryView struct {
	// Eligible is true only when every record agrees that the action started
	// and has no known outcome, or was cancelled before it started.
	Eligible bool     `json:"eligible"`
	Blocked  []string `json:"blocked_reasons"`
	// ReviewDigest identifies the outcome and evidence shown here. A retry
	// decision must present it, and is refused if what it names has changed.
	ReviewDigest string                      `json:"review_digest,omitempty"`
	Attempt      *db.ChatGPTPlanRetryAttempt `json:"attempt,omitempty"`
}

// planRecoveryCallView is one suspended or uncertain tool call.
type planRecoveryCallView struct {
	ResponseID    int64     `json:"response_id"`
	ResponseState string    `json:"response_state"`
	SessionID     string    `json:"session_id"`
	ToolUseID     string    `json:"tool_use_id"`
	Tool          string    `json:"tool"`
	Input         string    `json:"input"`
	InputDigest   string    `json:"input_digest"`
	IntentID      int64     `json:"intent_id,omitempty"`
	CallState     string    `json:"call_state"`
	Reason        string    `json:"reason,omitempty"`
	Dispatched    bool      `json:"dispatched"`
	Entries       int       `json:"entries"`
	UpdatedAt     time.Time `json:"updated_at"`
	// RetryOfAttempt is set on the re-issued call of a retry attempt.
	RetryOfAttempt int64 `json:"retry_of_attempt,omitempty"`

	ExecutionID  string                           `json:"execution_id,omitempty"`
	Receipt      *sandbox.ExecutionReceipt        `json:"runner_receipt,omitempty"`
	ReceiptError string                           `json:"runner_receipt_error,omitempty"`
	Evidence     *db.ChatGPTPlanExecutionEvidence `json:"evidence,omitempty"`
	Assessment   *db.ChatGPTPlanActionAssessment  `json:"assessment,omitempty"`

	// Class is what a resume would conclude for the call; empty while the task
	// is running, because a live call cannot be judged.
	Class       PlanActionClass `json:"class,omitempty"`
	ClassReason string          `json:"class_reason,omitempty"`
	// Decision names what the operator can do about the call:
	// safe_resume, retry_decision, superseded, blocked, or none.
	Decision string         `json:"decision"`
	Retry    *planRetryView `json:"retry,omitempty"`
}

type planRecoveryView struct {
	TaskID int64 `json:"task_id"`
	Paused bool  `json:"paused"`
	Held   bool  `json:"held"`
	// Owner: this_process, other_process or none.
	Owner string `json:"owner"`
	// ResumeAvailable is true when a resume decision would be accepted now.
	ResumeAvailable bool                             `json:"resume_available"`
	ResumeBlocked   []string                         `json:"resume_blocked"`
	Calls           []planRecoveryCallView           `json:"calls"`
	Attempts        []db.ChatGPTPlanRetryAttempt     `json:"retry_attempts"`
	Blocks          []db.ChatGPTPlanRecoveryBlock    `json:"recovery_blocks"`
	Claims          []db.ChatGPTPlanResumeClaim      `json:"claims"`
	Decisions       []db.ChatGPTPlanOperatorDecision `json:"operator_decisions"`
	// Consent is the state of the task's consent for this login session;
	// ConsentRenewable is false once it is revoked.
	Consent          db.ChatGPTPlanConsentState     `json:"consent"`
	ConsentRenewable bool                           `json:"consent_renewable"`
	ConsentRenewals  []db.ChatGPTPlanConsentRenewal `json:"consent_renewals"`
	// ModelUsage is what the task has asked of the model against its budget.
	ModelUsage db.ChatGPTPlanModelUsage `json:"model_usage"`
	// LiveResumeConfirmation is set for a live task: the phrase a resume
	// decision must carry, because resuming allows further live model requests.
	LiveResumeConfirmation string `json:"live_resume_confirmation,omitempty"`
	// LiveToolTier is the stored tool tier of a live pilot task: 0 is the
	// pilot's two tools, 1 adds read-only tools over the task's own records.
	LiveToolTier *int `json:"live_tool_tier,omitempty"`
	// LiveCapture is the evidence state of a live pilot task's single
	// request: whether it ran and what was captured for it. Missing means
	// it ran and nothing was captured.
	LiveCapture *db.ChatGPTPlanPilotCaptureState `json:"live_capture,omitempty"`
}

// planTaskStopped reports whether the task is paused in this process, so that
// no worker of this process is inside one of its tool calls.
func (s *Server) planTaskStopped(taskID int64) (*Task, bool) {
	t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok {
		return nil, false
	}
	return t, t.lifecycleSnapshot().Paused && s.engine.IsPaused(t.ID)
}

func (s *Server) planProviderBound(own *planOwnership) bool {
	s.planOwned.mu.Lock()
	defer s.planOwned.mu.Unlock()
	return own.provider
}

// planRecovery builds the operator's view. It writes nothing.
func (s *Server) planRecovery(ctx context.Context, taskID int64, actor string) (planRecoveryView, error) {
	pg := s.m.pg
	view := planRecoveryView{TaskID: taskID, Owner: "none", ResumeBlocked: []string{}, Calls: []planRecoveryCallView{}}
	runID, err := pg.ChatGPTPlanTaskOwner(ctx, taskID, actor)
	if err != nil {
		return view, err
	}
	if view.Held, err = pg.ChatGPTPlanTaskHeld(ctx, taskID); err != nil {
		return view, err
	}
	_, view.Paused = s.planTaskStopped(taskID)
	if s.planOwned.get(taskID) != nil {
		view.Owner = "this_process"
	} else if owned, err := pg.ChatGPTPlanTaskOwnedByLiveProcess(ctx, taskID); err != nil {
		return view, err
	} else if owned {
		view.Owner = "other_process"
	}
	consentErr := error(nil)
	if _, err := pg.ResolveChatGPTPlanTaskRun(ctx, runID, taskID, actor, s.pwdVersion.Load()); err != nil {
		if !errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
			return view, err
		}
		consentErr = err
	}
	var taskBlocked []string
	if !view.Paused {
		taskBlocked = append(taskBlocked, "the task is not stopped in this panel process")
	}
	if view.Owner == "other_process" {
		taskBlocked = append(taskBlocked, "another panel process owns the task")
	}
	if consentErr != nil {
		why, werr := pg.ChatGPTPlanRunRefusal(ctx, runID, taskID, actor, s.pwdVersion.Load())
		if werr != nil {
			why = ""
		}
		taskBlocked = append(taskBlocked, planRunRefusalText(why))
	}

	verdicts := map[string]PlanActionVerdict{}
	if view.Paused {
		report, err := s.planReconcile(ctx, taskID, false)
		if err != nil {
			return view, err
		}
		for _, v := range report.Verdicts {
			verdicts[fmt.Sprintf("%d/%s", v.ResponseID, v.ToolUseID)] = v
		}
		view.ResumeBlocked = append(view.ResumeBlocked, report.Blocked...)
	}
	// In plan validation mode the resume decision itself binds the provider.
	// In plan validation mode and in live pilot mode the resume decision
	// itself binds the provider.
	if own := s.planOwned.get(taskID); s.planValidation == nil && s.planPilot == nil && (own == nil || !s.planProviderBound(own)) {
		view.ResumeBlocked = append(view.ResumeBlocked, "this panel process has no guarded Plan provider for the task")
	}
	if s.planPilot != nil {
		// A live resume means further live model requests, so it needs the
		// task's confirmation phrase with the decision. Shown here so that
		// the operator knows before deciding; it does not block.
		view.LiveResumeConfirmation = planPilotConfirmation(taskID)
		if pilot, perr := pg.ChatGPTPlanPilotTaskOf(ctx, taskID); perr == nil && pilot != nil {
			view.LiveToolTier = &pilot.ToolTier
			if capture, cerr := pg.ChatGPTPlanPilotCapture(ctx, taskID); cerr == nil {
				view.LiveCapture = &capture
			}
		}
		if reason := s.planPilotResumeBlocked(ctx, taskID); reason != "" {
			view.ResumeBlocked = append(view.ResumeBlocked, reason)
		}
	}
	view.ResumeBlocked = append(view.ResumeBlocked, taskBlocked...)
	view.ResumeAvailable = len(view.ResumeBlocked) == 0

	calls, err := pg.ChatGPTPlanRecoveryCalls(ctx, taskID)
	if err != nil {
		return view, err
	}
	if view.Attempts, err = pg.ChatGPTPlanRetryAttempts(ctx, taskID); err != nil {
		return view, err
	}
	if view.Blocks, err = pg.ChatGPTPlanRecoveryBlocks(ctx, taskID); err != nil {
		return view, err
	}
	if view.Claims, err = pg.ChatGPTPlanResumeClaims(ctx, taskID); err != nil {
		return view, err
	}
	if view.Decisions, err = pg.ChatGPTPlanOperatorDecisions(ctx, taskID); err != nil {
		return view, err
	}
	if view.Consent, err = pg.ChatGPTPlanTaskConsent(ctx, taskID, actor, s.pwdVersion.Load()); err != nil {
		return view, err
	}
	view.ConsentRenewable = view.Consent.State != "revoked"
	if view.ModelUsage, err = pg.ChatGPTPlanModelUsageOf(ctx, taskID); err != nil {
		return view, err
	}
	if view.ConsentRenewals, err = pg.ChatGPTPlanConsentRenewals(ctx, taskID); err != nil {
		return view, err
	}
	unresolved := map[int64]int{}
	for _, c := range calls {
		if c.Call.State == db.PlanCallReceived || c.Call.State == db.PlanCallExecuting {
			unresolved[c.ResponseID]++
		}
	}
	runner, _ := s.sandboxClient.(durableSandboxClient)
	id := strconv.FormatInt(taskID, 10)
	for _, rc := range calls {
		c := rc.Call
		v := planRecoveryCallView{ResponseID: rc.ResponseID, ResponseState: rc.ResponseState, SessionID: rc.SessionID, ToolUseID: c.ToolUseID, Tool: c.ToolName,
			Input: c.Input, InputDigest: c.InputDigest, IntentID: c.IntentID, CallState: c.State, Reason: c.Reason, Dispatched: c.Dispatched, Entries: c.Attempts,
			UpdatedAt: rc.UpdatedAt, Decision: "none"}
		if len(v.Input) > 8192 {
			v.Input = v.Input[:8192] + "…"
		}
		var attempt *db.ChatGPTPlanRetryAttempt
		for n := range view.Attempts {
			a := &view.Attempts[n]
			if a.OriginalResponseID == rc.ResponseID && a.OriginalToolUseID == c.ToolUseID {
				attempt = a
			}
			if a.RetryResponseID == rc.ResponseID && a.RetryToolUseID == c.ToolUseID {
				v.RetryOfAttempt = a.ID
			}
		}
		var admission db.ChatGPTPlanAdmission
		admitted := false
		if c.Dispatched && c.IntentID > 0 {
			if admission, admitted, err = pg.ChatGPTPlanStoredAdmission(ctx, taskID, c.IntentID); err != nil {
				return view, err
			}
			if v.Assessment, err = pg.ChatGPTPlanActionAssessmentFor(ctx, taskID, c.IntentID); err != nil {
				return view, err
			}
		}
		receiptOK := false
		if admitted {
			v.ExecutionID = admission.ExecutionID
			evidence, err := pg.ChatGPTPlanExecutionEvidenceFor(ctx, taskID, admission.ExecutionID)
			if err != nil {
				return view, err
			}
			v.Evidence = &evidence
			if runner == nil {
				v.ReceiptError = "no durable runner client is configured"
			} else {
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				receipt, rerr := runner.Execution(rctx, id, admission.ExecutionID)
				cancel()
				switch {
				case errors.Is(rerr, sandbox.ErrNotFound):
					v.ReceiptError = "the runner has no receipt for the admitted execution"
				case rerr != nil:
					v.ReceiptError = "the runner receipt could not be read: " + rerr.Error()
				case receipt.ID != admission.ExecutionID || receipt.TaskID != id || receipt.ActionKey != planActionKey(c.IntentID) || receipt.RequestDigest != admission.RequestDigest:
					// Shown, because the operator has to see the contradiction.
					v.Receipt = &receipt
					v.ReceiptError = "the runner receipt does not match the admitted execution"
				default:
					v.Receipt, receiptOK = &receipt, true
				}
			}
		}
		if verdict, ok := verdicts[fmt.Sprintf("%d/%s", rc.ResponseID, c.ToolUseID)]; ok {
			v.Class, v.ClassReason = verdict.Class, verdict.Reason
		} else if c.State == db.PlanCallUncertain {
			// An uncertain call of a closed response: a retry superseded it.
			v.Class, v.ClassReason = PlanActionUncertain, c.Reason
			if attempt != nil {
				v.Class = PlanActionSuperseded
			}
		}
		switch v.Class {
		case PlanActionNotStarted, PlanActionCompleted:
			v.Decision = "safe_resume"
		case PlanActionSuperseded:
			v.Decision = "superseded"
		case PlanActionUnavailable, PlanActionUncertain:
			// An entered call that a resume would find uncertain is recorded
			// as uncertain by that resume decision; retry is offered after.
			v.Decision = "blocked"
		}
		if c.State == db.PlanCallUncertain {
			retry := &planRetryView{Blocked: []string{}, Attempt: attempt}
			block := func(format string, args ...any) { retry.Blocked = append(retry.Blocked, fmt.Sprintf(format, args...)) }
			if attempt != nil {
				block("retry attempt %d already exists for this action", attempt.ID)
			}
			if !view.Held {
				block("the task is not held")
			}
			for _, reason := range taskBlocked {
				block("%s", reason)
			}
			if !c.Dispatched || c.IntentID <= 0 {
				block("the call never reached the sandbox dispatch; only a sandbox action can be retried")
			} else if !admitted {
				block("the action has no runner admission")
			} else if !receiptOK {
				block("%s", v.ReceiptError)
			} else {
				switch v.Receipt.State {
				case "started", "not_executed":
				case "completed":
					block("the runner reports the execution completed; a retry would repeat an action that is known to have run")
				case "reserved":
					block("the runner reports the execution was never started, which contradicts its uncertain record")
				default:
					block("the runner receipt is in an unknown state %q", v.Receipt.State)
				}
			}
			if v.Assessment != nil && v.Assessment.Outcome == "confirmed_completed" {
				block("an operator assessment records this action as completed")
			}
			if n := unresolved[rc.ResponseID]; n > 0 {
				block("%d other tool call(s) of the same model response are unresolved", n)
			}
			retry.Eligible = len(retry.Blocked) == 0
			if retry.Eligible {
				retry.ReviewDigest = planReviewDigest(taskID, v)
				v.Decision = "retry_decision"
			} else if attempt == nil {
				v.Decision = "blocked"
			}
			v.Retry = retry
		}
		view.Calls = append(view.Calls, v)
	}
	return view, nil
}

// planReviewDigest identifies the outcome and evidence of an uncertain action
// as the recovery view shows them. It changes when any of them changes.
func planReviewDigest(taskID int64, v planRecoveryCallView) string {
	shown := struct {
		TaskID      int64
		ResponseID  int64
		ToolUseID   string
		Tool        string
		InputDigest string
		IntentID    int64
		CallState   string
		Reason      string
		ExecutionID string
		Receipt     *sandbox.ExecutionReceipt
		Evidence    *db.ChatGPTPlanExecutionEvidence
		Assessment  string
	}{taskID, v.ResponseID, v.ToolUseID, v.Tool, v.InputDigest, v.IntentID, v.CallState, v.Reason, v.ExecutionID, v.Receipt, v.Evidence, ""}
	if v.Assessment != nil {
		shown.Assessment = v.Assessment.Outcome
	}
	raw, _ := json.Marshal(shown)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func planOperatorTask(w http.ResponseWriter, r *http.Request) (int64, bool) {
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "invalid task")
		return 0, false
	}
	return taskID, true
}

func decodePlanDecision(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		writeErr(w, 400, "invalid request")
		return false
	}
	return true
}

func (s *Server) chatgptPlanRecovery(w http.ResponseWriter, r *http.Request) {
	if s.planDB(w) == nil {
		return
	}
	taskID, ok := planOperatorTask(w, r)
	if !ok {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	view, err := s.planRecovery(r.Context(), taskID, actor)
	if err != nil {
		if errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
			writeErr(w, 403, "Forbidden")
		} else {
			writeErr(w, 503, errDataSourceUnavailable)
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}

// chatgptPlanOperatorTasks lists the caller's own guarded tasks, those needing
// a decision first. It reads only; a task of another account is never listed.
func (s *Server) chatgptPlanOperatorTasks(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	tasks, err := pg.ChatGPTPlanOperatorTasks(r.Context(), actor, s.pwdVersion.Load(), 200)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"tasks": tasks})
}

// planOperatorDecision is the part every decision shares: the authenticated
// owner, the current login session, and the audit record.
type planOperatorDecision struct {
	s        *Server
	taskID   int64
	actor    string
	version  int64
	decision string
	why      string
	response int64
	toolUse  string
}

// finish records the decision's outcome and answers the request.
func (d *planOperatorDecision) finish(w http.ResponseWriter, status int, outcome, detail string, body map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.s.m.pg.RecordChatGPTPlanOperatorDecision(ctx, d.taskID, d.actor, d.version, d.decision, d.why, outcome, detail, d.response, d.toolUse); err != nil && outcome == "accepted" {
		// The decision took effect; its audit row did not. Say so.
		detail += " (operator decision record failed: " + err.Error() + ")"
	}
	if body == nil {
		body = map[string]any{}
	}
	body["outcome"], body["detail"] = outcome, detail
	if status >= 400 {
		body["error"] = detail
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, body)
}

// begin authenticates a decision. It answers the request itself when the
// caller is not the task's owner in a current login session, or when the
// decision is malformed; such a request is not an operator decision and is not
// recorded as one.
func (s *Server) beginPlanOperatorDecision(w http.ResponseWriter, r *http.Request, want, decision, justification string) (*planOperatorDecision, bool) {
	pg := s.planDB(w)
	if pg == nil {
		return nil, false
	}
	taskID, ok := planOperatorTask(w, r)
	if !ok {
		return nil, false
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return nil, false
	}
	if _, err := pg.ChatGPTPlanTaskOwner(r.Context(), taskID, actor); err != nil {
		if errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
			writeErr(w, 403, "Forbidden")
		} else {
			writeErr(w, 503, errDataSourceUnavailable)
		}
		return nil, false
	}
	if s.planPilot != nil && want != "resume" {
		// A live task can be resumed (with its confirmation phrase), nothing
		// else: its single GET is claimed once and is never retried, and no
		// other decision is offered for it.
		writeErr(w, 409, "a live task can only be resumed; its single approved request is never retried")
		return nil, false
	}
	why := strings.TrimSpace(justification)
	if decision != want || why == "" || len(why) > 4096 {
		writeErr(w, 400, fmt.Sprintf("an explicit %q decision with a justification is required", want))
		return nil, false
	}
	return &planOperatorDecision{s: s, taskID: taskID, actor: actor, version: s.pwdVersion.Load(), decision: want, why: why}, true
}

// chatgptPlanOperatorResume is the operator's decision to continue a held
// guarded task. It is the only HTTP path that can: the ordinary task controls
// refuse a guarded task that has anything unreconciled. The work is done by
// resumeGuardedPlanTask, which reconciles every suspended call against the
// runner and continues only when none has an unknown outcome.
func (s *Server) chatgptPlanOperatorResume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decision      string `json:"decision"`
		Justification string `json:"justification"`
		// Confirm is required for a live task: the task's confirmation phrase.
		Confirm string `json:"confirm"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	d, ok := s.beginPlanOperatorDecision(w, r, "resume", body.Decision, body.Justification)
	if !ok {
		return
	}
	if s.planPilot != nil && body.Confirm != planPilotConfirmation(d.taskID) {
		writeErr(w, 400, fmt.Sprintf("resuming a live task allows further live model requests to OpenAI on the connected ChatGPT plan; confirm with exactly %q", planPilotConfirmation(d.taskID)))
		return
	}
	s.planOwned.decide.Lock()
	defer s.planOwned.decide.Unlock()
	runID, err := s.m.pg.ChatGPTPlanTaskOwner(r.Context(), d.taskID, d.actor)
	if err != nil {
		writeErr(w, 403, "Forbidden")
		return
	}
	// A live task gets its production provider back from the owner's
	// authenticated, confirmed request, exactly as at its start: consent,
	// ownership, account and scopes are checked again, and the provider is
	// handed over only inside the task's continuation journal. Nothing is
	// bound for a task that is finished, is not a pilot, or whose account
	// already has another live task in flight.
	if s.planPilot != nil {
		s.planPilotRT.mu.Lock()
		defer s.planPilotRT.mu.Unlock()
		// From the check to the task claim is one step for every panel
		// process on the database.
		if account, aerr := s.m.pg.ChatGPTPlanPilotAccount(r.Context(), d.taskID); aerr == nil && account != 0 {
			release, lerr := s.m.pg.AcquireChatGPTPlanAccountAdmission(r.Context(), account)
			if lerr != nil {
				d.finish(w, 503, "blocked", "the account's admission lock could not be taken", map[string]any{"report": PlanReconciliation{TaskID: d.taskID}})
				return
			}
			defer release()
		}
		if reason := s.planPilotResumeBlocked(r.Context(), d.taskID); reason != "" {
			d.finish(w, 409, "blocked", reason, map[string]any{"report": PlanReconciliation{TaskID: d.taskID}})
			return
		}
		if err := s.bindPlanPilot(r, runID, d.taskID); err != nil {
			detail := s.planBindRefusal(r, runID, d.taskID, err)
			d.finish(w, 409, "blocked", detail, map[string]any{"report": PlanReconciliation{TaskID: d.taskID}})
			return
		}
		log.Printf("[plan-pilot] task %d: live provider bound again for a resume decided by %s", d.taskID, d.actor)
	}
	// In plan validation mode the operator's authenticated request is what
	// gives this process the task's guarded provider. Outside it there is none,
	// and the resume below refuses.
	if s.planValidation != nil {
		if err := s.bindPlanValidation(r, runID, d.taskID); err != nil {
			detail := "the guarded provider could not be bound: " + err.Error()
			switch {
			case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
				detail = "consent for this task is revoked, expired, or belongs to another login session"
			case errors.Is(err, db.ErrChatGPTPlanTaskClaimed):
				detail = "another panel process owns the task: " + err.Error()
			}
			d.finish(w, 409, "blocked", detail, map[string]any{"report": PlanReconciliation{TaskID: d.taskID}})
			return
		}
	}
	report, err := s.resumeGuardedPlanTask(r, runID, d.taskID)
	out := map[string]any{"report": report}
	switch {
	case err == nil:
		d.finish(w, 200, "accepted", fmt.Sprintf("%d suspended tool call(s) reconciled; task resumed", len(report.Verdicts)), out)
	case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
		d.finish(w, 409, "blocked", s.planBindRefusal(r, runID, d.taskID, err), out)
	case errors.Is(err, db.ErrChatGPTPlanTaskClaimed):
		d.finish(w, 409, "blocked", "another panel process owns the task", out)
	case errors.Is(err, db.ErrChatGPTPlanActionReconciliation):
		detail := strings.Join(report.Blocked, "; ")
		if detail == "" {
			detail = err.Error()
		}
		d.finish(w, 409, "blocked", detail, out)
	default:
		d.finish(w, 409, "blocked", "the task was not resumed: "+err.Error(), out)
	}
}

// chatgptPlanRenewConsent records a fresh consent of the task's owner for a
// guarded task whose consent expired or belongs to an earlier login session.
// It changes the authorization's expiry and session version and nothing else:
// no hold is released, no call is reconciled, no process gains or loses the
// task, and nothing runs. The task continues only through a resume decision.
func (s *Server) chatgptPlanRenewConsent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Consent       bool   `json:"consent"`
		Justification string `json:"justification"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	taskID, ok := planOperatorTask(w, r)
	if !ok {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	if _, err := pg.ChatGPTPlanTaskOwner(r.Context(), taskID, actor); err != nil {
		if errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
			writeErr(w, 403, "Forbidden")
		} else {
			writeErr(w, 503, errDataSourceUnavailable)
		}
		return
	}
	why := strings.TrimSpace(body.Justification)
	if !body.Consent || why == "" || len(why) > 4096 {
		writeErr(w, 400, "explicit consent with a justification is required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	renewal, err := pg.RenewChatGPTPlanTaskConsent(r.Context(), taskID, actor, s.pwdVersion.Load(), true, why, time.Now().Add(time.Hour))
	switch {
	case err == nil:
		log.Printf("[plan] task %d: consent renewed by %s until %s", taskID, actor, renewal.ExpiresAt.UTC().Format(time.RFC3339))
		writeJSON(w, 200, map[string]any{"outcome": "accepted", "renewal": renewal})
	case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
		writeJSON(w, 409, map[string]any{"outcome": "refused", "detail": "consent for this task cannot be renewed: it is revoked, already current for this login session, or its account or model profile is no longer usable"})
	default:
		writeErr(w, 503, errDataSourceUnavailable)
	}
}

// chatgptPlanExtendBudget is the owner's decision to allow a guarded task more
// model requests. It records the extension and nothing else: the task stays
// held until it is resumed, and every call still needs what it needed before.
func (s *Server) chatgptPlanExtendBudget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Consent       bool   `json:"consent"`
		AddRequests   int    `json:"add_requests"`
		Justification string `json:"justification"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	taskID, ok := planOperatorTask(w, r)
	if !ok {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	if _, err := pg.ChatGPTPlanTaskOwner(r.Context(), taskID, actor); err != nil {
		if errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
			writeErr(w, 403, "Forbidden")
		} else {
			writeErr(w, 503, errDataSourceUnavailable)
		}
		return
	}
	if s.planPilot != nil {
		writeErr(w, 409, "the model request budget of a live pilot task cannot be extended")
		return
	}
	why := strings.TrimSpace(body.Justification)
	if !body.Consent || why == "" || len(why) > 2000 || body.AddRequests < 1 || body.AddRequests > 1000 {
		writeErr(w, 400, "explicit consent, 1 to 1000 added requests and a justification are required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	usage, err := pg.ExtendChatGPTPlanModelBudget(r.Context(), taskID, actor, s.pwdVersion.Load(), true, body.AddRequests, why)
	switch {
	case err == nil:
		log.Printf("[plan] task %d: model request budget extended by %d by %s (now %d of %d used)", taskID, body.AddRequests, actor, usage.Requests, usage.Limit)
		writeJSON(w, 200, map[string]any{"outcome": "accepted", "model_usage": usage})
	case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
		writeErr(w, 403, "Forbidden")
	default:
		writeJSON(w, 409, map[string]any{"outcome": "refused", "detail": "the budget was not extended: the task's consent is not current for this login session"})
	}
}

// chatgptPlanOperatorRetry is the operator's decision to retry one uncertain
// action. It creates the linked attempt and nothing else: no hold is released
// and nothing is sent to the runner. The decision must name the outcome and
// evidence the operator was shown (review_digest), acknowledge that the
// external effect may happen twice, and give consent; anything missing,
// changed or contradictory blocks.
func (s *Server) chatgptPlanOperatorRetry(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decision                   string `json:"decision"`
		ResponseID                 int64  `json:"response_id"`
		ToolUseID                  string `json:"tool_use_id"`
		Justification              string `json:"justification"`
		AcknowledgeDuplicateEffect bool   `json:"acknowledge_duplicate_effect"`
		Consent                    bool   `json:"consent"`
		ReviewDigest               string `json:"review_digest"`
	}
	if !decodePlanDecision(w, r, &body) {
		return
	}
	d, ok := s.beginPlanOperatorDecision(w, r, "retry", body.Decision, body.Justification)
	if !ok {
		return
	}
	if body.ResponseID <= 0 || body.ToolUseID == "" || len(body.ToolUseID) > 256 {
		writeErr(w, 400, "the action to retry must be named")
		return
	}
	d.response, d.toolUse = body.ResponseID, body.ToolUseID
	s.planOwned.decide.Lock()
	defer s.planOwned.decide.Unlock()
	if !body.AcknowledgeDuplicateEffect || !body.Consent {
		d.finish(w, 409, "refused", "a retry needs explicit consent and acknowledgement that the external effect may happen twice", nil)
		return
	}
	ctx := r.Context()
	pg := s.m.pg
	runID, err := pg.ChatGPTPlanTaskOwner(ctx, d.taskID, d.actor)
	if err != nil {
		writeErr(w, 403, "Forbidden")
		return
	}
	if _, stopped := s.planTaskStopped(d.taskID); !stopped {
		d.finish(w, 409, "blocked", "the task is not stopped in this panel process", nil)
		return
	}
	// This process must own the task: no other panel may be running it, and
	// the claim re-reads consent for this login session.
	if _, err := s.ownGuardedPlanTask(ctx, runID, d.taskID, d.actor, d.version); err != nil {
		switch {
		case errors.Is(err, db.ErrChatGPTPlanTaskClaimed):
			d.finish(w, 409, "blocked", "another panel process owns the task", nil)
		case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
			d.finish(w, 409, "blocked", s.planBindRefusal(r, runID, d.taskID, err), nil)
		default:
			d.finish(w, 409, "blocked", "task ownership could not be established: "+err.Error(), nil)
		}
		return
	}
	view, err := s.planRecovery(ctx, d.taskID, d.actor)
	if err != nil {
		d.finish(w, 409, "blocked", "the action's current outcome could not be read: "+err.Error(), nil)
		return
	}
	var call *planRecoveryCallView
	for n := range view.Calls {
		if view.Calls[n].ResponseID == body.ResponseID && view.Calls[n].ToolUseID == body.ToolUseID {
			call = &view.Calls[n]
		}
	}
	switch {
	case call == nil || call.Retry == nil:
		d.finish(w, 409, "blocked", "this task has no such uncertain action", nil)
		return
	case call.Retry.Attempt != nil:
		d.finish(w, 409, "refused", fmt.Sprintf("retry attempt %d already exists for this action", call.Retry.Attempt.ID), map[string]any{"attempt": call.Retry.Attempt})
		return
	case !call.Retry.Eligible:
		d.finish(w, 409, "blocked", strings.Join(call.Retry.Blocked, "; "), nil)
		return
	case body.ReviewDigest == "" || body.ReviewDigest != call.Retry.ReviewDigest:
		d.finish(w, 409, "blocked", "the action's outcome or evidence is not what was reviewed; load the recovery view again before deciding", nil)
		return
	}
	attempt, err := pg.AuthorizeChatGPTPlanRetry(ctx, db.ChatGPTPlanRetryRequest{
		TaskID: d.taskID, ResponseID: body.ResponseID, ToolUseID: body.ToolUseID,
		Actor: d.actor, SessionVersion: d.version, Instance: s.planInstance(),
		Justification: d.why, AcknowledgeDuplicateEffect: body.AcknowledgeDuplicateEffect, Consent: body.Consent,
		ReviewedDigest: body.ReviewDigest, ObservedExecutionID: call.Receipt.ID, ObservedReceiptState: call.Receipt.State,
		SessionID: agent.WorkerSessionID, Message: agent.ReissuedToolCall,
	})
	switch {
	case err == nil:
		// The accepted decision was recorded in the same transaction.
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 201, map[string]any{"outcome": "accepted", "attempt": attempt, "executed": false, "hold_released": false,
			"detail": "The retry attempt is recorded. Nothing has run. Resume the task; the re-issued call then waits for a new human approval."})
	case errors.Is(err, db.ErrChatGPTPlanRetryExists):
		d.finish(w, 409, "refused", fmt.Sprintf("retry attempt %d already exists for this action", attempt.ID), map[string]any{"attempt": attempt})
	case errors.Is(err, db.ErrChatGPTPlanRetryBlocked):
		d.finish(w, 409, "blocked", strings.TrimPrefix(err.Error(), db.ErrChatGPTPlanRetryBlocked.Error()+": "), nil)
	case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
		d.finish(w, 409, "blocked", "the retry is not authorized for this task and login session", nil)
	default:
		d.finish(w, 409, "blocked", "the retry attempt was not recorded: "+err.Error(), nil)
	}
}
