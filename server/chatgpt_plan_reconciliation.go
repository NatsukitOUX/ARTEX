package server

import (
	"context"
	"errors"
	"github.com/Autumn-27/artex/sandbox"
	"net/http"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
)

// These two routes are investigation-only. Neither can release a recovery
// hold, recreate a provider, mark a finding verified, or authorize a retry;
// an assessment is evidence for the operator's later decision, which is taken
// through the recovery routes in chatgpt_plan_operator.go.
func (s *Server) chatgptPlanActionReview(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, 400, "invalid task")
		return
	}
	actions, err := pg.ChatGPTPlanActionReviews(r.Context(), taskID, s.approver(r))
	if err != nil {
		if errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
			writeErr(w, 403, "Forbidden")
		} else {
			writeErr(w, 503, errDataSourceUnavailable)
		}
		return
	}
	approvals, err := pg.ListTaskIntercepts(strconv.FormatInt(taskID, 10))
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	details := make([]*db.InterceptDetail, 0, len(approvals))
	for _, a := range approvals {
		v, err := pg.GetInterceptDetail(a.ID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		details = append(details, v)
	}
	findings, _, err := pg.ListFindingsPage(db.FindingFilter{TaskID: strconv.FormatInt(taskID, 10)}, 1, 100)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	bindings := make(map[int64]*db.FindingTraffic)
	for _, f := range findings {
		evidence, err := pg.GetFindingTraffic(r.Context(), f.ID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		bindings[f.ID] = evidence
	}
	// Runner receipts are retrieved by the immutable server-side action link.
	// Human assertions cannot supply IDs or turn a missing receipt into success.
	receipts := make(map[int64]sandbox.ExecutionReceipt)
	receiptCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	for _, a := range actions {
		id, err := pg.ChatGPTPlanRunnerAdmission(r.Context(), taskID, a.IntentID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		if id == "" {
			continue
		}
		if runner, ok := s.sandboxClient.(durableSandboxClient); ok {
			receipt, err := runner.Execution(receiptCtx, strconv.FormatInt(taskID, 10), id)
			if err == nil && receipt.TaskID == strconv.FormatInt(taskID, 10) && receipt.ID == id {
				receipts[a.IntentID] = receipt
			}
		}
	}
	// The task relationship is real; a per-action evidence link is NOT available.
	// Do not infer one from timestamps, tool inputs or a successful tool result.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"task_id": taskID, "actions": actions, "runner_receipts": receipts, "task_approvals": details, "task_findings": findings, "task_evidence": bindings, "findings_page_size": 100,
		"lineage_complete": false, "retry_allowed": false, "blocked_reason": "operator assessments do not release execution; resume and retry are separate operator decisions in the recovery view"})
}

func (s *Server) chatgptPlanAssessAction(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	taskID, e1 := strconv.ParseInt(r.PathValue("id"), 10, 64)
	intentID, e2 := strconv.ParseInt(r.PathValue("intent"), 10, 64)
	if e1 != nil || e2 != nil || taskID <= 0 || intentID <= 0 {
		writeErr(w, 400, "invalid action")
		return
	}
	var body struct {
		Outcome       string `json:"outcome"`
		Justification string `json:"justification"`
	}
	if !decodePlanBody(w, r, &body) {
		return
	}
	// Identity and session version come only from the current ARTEX session.
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	if _, err := pg.ChatGPTPlanActionReviews(r.Context(), taskID, actor); err != nil {
		writeErr(w, 403, "Forbidden")
		return
	}
	err := pg.AssessChatGPTPlanAction(r.Context(), taskID, intentID, actor, s.pwdVersion.Load(), body.Outcome, body.Justification)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrChatGPTPlanAssessmentConflict):
			writeErr(w, 409, err.Error())
		case errors.Is(err, db.ErrChatGPTPlanRunUnauthorized):
			writeErr(w, 400, "invalid assessment")
		default:
			writeErr(w, 503, errDataSourceUnavailable)
		}
		return
	}
	writeJSON(w, 201, map[string]any{"recorded": true, "retry_allowed": false, "execution_state": "blocked"})
}
