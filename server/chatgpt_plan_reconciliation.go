package server

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Autumn-27/artex/db"
)

// These routes are investigation-only. No request can release a recovery hold,
// recreate a provider, mark a finding verified, or dispatch a retry.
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
	// The task relationship is real; a per-action evidence link is NOT available.
	// Do not infer one from timestamps, tool inputs or a successful tool result.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"task_id": taskID, "actions": actions, "task_approvals": details, "task_findings": findings, "task_evidence": bindings, "findings_page_size": 100,
		"lineage_complete": false, "retry_allowed": false, "blocked_reason": "durable runner-to-exchange execution lineage is unavailable; operator assessments do not release execution"})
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
