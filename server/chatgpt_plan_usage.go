package server

import (
	"net/http"
	"strconv"
)

// chatgptPlanUsage is the owner's view of the usage ledger: what was asked of
// the model through guarded ChatGPT Plan tasks, by day and by task, and what
// counts against today's limits. It returns counts, token totals and fixed
// failure labels: the ledger holds nothing of a request or a response.
//
// The limits are ARTEX's own, set by its operator. They say nothing about
// what a ChatGPT subscription allows.
func (s *Server) chatgptPlanUsage(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	actor := s.approver(r)
	if actor == "" {
		writeErr(w, 401, "Unauthorized")
		return
	}
	days := 7
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 366 {
			writeErr(w, 400, "days must be a whole number from 1 to 366")
			return
		}
		days = n
	}
	ledger, err := pg.ChatGPTPlanUsage(r.Context(), actor, days)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	out := map[string]any{"days": days, "ledger": ledger, "live_mode": s.planPilot != nil, "automatic_live_retries": 0}
	if s.planPilot != nil {
		configured := s.planPilot.requestLimits()
		limits, err := pg.ChatGPTPlanEffectiveLimits(r.Context(), configured)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		remaining := map[string]int{}
		for account, used := range ledger.Today.Accounts {
			remaining[strconv.FormatInt(account, 10)] = max(limits.AccountPerDay-used, 0)
		}
		out["limits"] = map[string]any{
			"task_requests":            s.planPilot.taskRequests(),
			"account_daily_requests":   limits.AccountPerDay,
			"system_daily_requests":    limits.SystemPerDay,
			"active_tasks_per_account": 1,
			// What this panel was started with. The numbers above are the
			// ones in force: the lowest any panel on this database declared.
			"configured_account_daily_requests": configured.AccountPerDay,
			"configured_system_daily_requests":  configured.SystemPerDay,
			"day":                               "UTC",
			"note":                              "ARTEX's own limits, not those of a ChatGPT subscription",
		}
		// Who changed the stored limits, and from what: the audit trail of
		// every lowering and every deliberate raise.
		if changes, err := pg.ChatGPTPlanCeilingHistory(r.Context(), 20); err == nil {
			out["limit_changes"] = changes
		}
		out["remaining_today"] = map[string]any{"accounts": remaining, "system": max(limits.SystemPerDay-ledger.Today.System, 0)}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}
