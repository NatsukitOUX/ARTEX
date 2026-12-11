package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// A held guarded task outlives its one-hour consent and the login session that
// gave it. Its owner can consent again; that changes the authorization's expiry
// and session only, and decides nothing else.
func TestPlanConsentRenewalIsTheOwnersAndChangesNothingElse(t *testing.T) {
	f := newPlanOpFixture(t)
	mine := f.uncertain("ARTEX", "started")
	theirs := f.uncertain("someone-else", "started")
	pg := f.m.pg
	ctx := t.Context()
	renew := `{"consent":true,"justification":"task was held overnight"}`
	identity := func(o *planOpTask) string {
		t.Helper()
		var s string
		if err := pg.QueryRowContext(ctx, `SELECT concat_ws('|',a.run_id,a.task_id,a.actor_subject,a.account_id,a.profile_id,a.model,a.consented_at,
 (SELECT count(*) FROM chatgpt_plan_resume_claims c WHERE c.task_id=a.task_id),
 (SELECT count(*) FROM chatgpt_plan_sandbox_dispatches j WHERE j.task_id=a.task_id),
 (SELECT count(*) FROM chatgpt_plan_operator_decisions d WHERE d.task_id=a.task_id))
 FROM chatgpt_plan_run_authorizations a WHERE a.task_id=$1`, o.id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before, owner := identity(mine), mine.view().Owner

	// Authentication and ownership.
	stale, err := signJWTVersion(f.s.jwtKey, 7)
	if err != nil {
		t.Fatal(err)
	}
	for name, bearer := range map[string]string{"no session": "", "forged": "not-a-token", "other password version": stale} {
		if w := f.do("POST", mine.path("/consent"), renew, bearer); w.Code != 401 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := f.do("POST", theirs.path("/consent"), renew, f.token); w.Code != 403 {
		t.Fatalf("task of another owner: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{"consent":false,"justification":"x"}`, `{"consent":true,"justification":" "}`, `{"consent":true}`,
		`{"justification":"x"}`, `{"consent":true,"justification":"x","expires_at":"2999-01-01T00:00:00Z"}`, `{"consent":true,"justification":"x","session_version":9}`, `nope`} {
		if w := f.do("POST", mine.path("/consent"), body, f.token); w.Code != 400 {
			t.Fatalf("body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if v := mine.view(); v.Consent.State != "current" || !v.ConsentRenewable || len(v.ConsentRenewals) != 0 {
		t.Fatalf("consent before: %+v", v.Consent)
	}

	// Expired consent blocks every decision, and renewing it is the only thing
	// the renewal does.
	if _, err := pg.ExecContext(ctx, `UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE task_id=$1`, mine.id); err != nil {
		t.Fatal(err)
	}
	v := mine.view()
	if v.Consent.State != "expired" || v.ResumeAvailable || mine.original().Retry.Eligible {
		t.Fatalf("expired consent: %+v resume=%v", v.Consent, v.ResumeAvailable)
	}
	digest := mine.original().Retry.ReviewDigest
	if w := f.do("POST", mine.path("/retry"), mine.retryBody(digest, true, true), f.token); w.Code != 409 {
		t.Fatalf("retry on expired consent: %d %s", w.Code, w.Body.String())
	}
	decisions := mine.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1`)
	w := f.do("POST", mine.path("/consent"), renew, f.token)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"accepted"`) {
		t.Fatalf("renewal: %d %s", w.Code, w.Body.String())
	}
	mine.untouched("consent renewal")
	if n := mine.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1`); n != decisions {
		t.Fatalf("renewal recorded an operator decision: %d", n)
	}
	v = mine.view()
	if v.Consent.State != "current" || len(v.ConsentRenewals) != 1 || v.ConsentRenewals[0].Actor != "ARTEX" || v.ConsentRenewals[0].Justification != "task was held overnight" || v.Owner != owner {
		t.Fatalf("after renewal: %+v %+v owner=%s", v.Consent, v.ConsentRenewals, v.Owner)
	}
	if !mine.original().Retry.Eligible {
		t.Fatalf("retry not offered after renewal: %+v", mine.original().Retry)
	}
	// Same counts, same identity: only expiry moved. (The decision count is
	// part of the identity string, so compare it without the retry refusal.)
	if got := identity(mine); strings.Join(strings.Split(got, "|")[:9], "|") != strings.Join(strings.Split(before, "|")[:9], "|") {
		t.Fatalf("identity or journals changed:\n%s\n%s", before, got)
	}
	// Consenting again while it is current is one more recorded renewal with
	// a later expiry, never a silent one.
	if w := f.do("POST", mine.path("/consent"), renew, f.token); w.Code != 200 {
		t.Fatalf("second renewal: %d %s", w.Code, w.Body.String())
	}
	if n := mine.count(`SELECT count(*) FROM chatgpt_plan_consent_renewals WHERE task_id=$1`); n != 2 {
		t.Fatalf("renewal records: %d", n)
	}

	// A new login session: nothing works until that session consents.
	f.s.applyPasswordVersion(2)
	if w := f.do("POST", mine.path("/consent"), renew, f.token); w.Code != 401 {
		t.Fatalf("old session renewing after a password change: %d", w.Code)
	}
	fresh, err := signJWTVersion(f.s.jwtKey, 2)
	if err != nil {
		t.Fatal(err)
	}
	f.token = fresh
	if v := mine.view(); v.Consent.State != "other_session" || mine.original().Retry.Eligible {
		t.Fatalf("other session: %+v", v.Consent)
	}
	if w := f.do("POST", mine.path("/consent"), renew, fresh); w.Code != 200 {
		t.Fatalf("renewal by the new session: %d %s", w.Code, w.Body.String())
	}
	if v := mine.view(); v.Consent.State != "current" || !mine.original().Retry.Eligible {
		t.Fatalf("after session renewal: %+v", v.Consent)
	}
	mine.untouched("session renewal")

	// Revocation is final: no renewal, and the view says so.
	if _, err := pg.ExecContext(ctx, `UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, mine.id); err != nil {
		t.Fatal(err)
	}
	w = f.do("POST", mine.path("/consent"), renew, fresh)
	var out struct{ Outcome, Detail string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 409 || out.Outcome != "refused" {
		t.Fatalf("renewal of revoked consent: %d %s", w.Code, w.Body.String())
	}
	if v := mine.view(); v.Consent.State != "revoked" || v.ConsentRenewable || v.ResumeAvailable {
		t.Fatalf("revoked: %+v renewable=%v", v.Consent, v.ConsentRenewable)
	}
	mine.untouched("refused renewal")
	theirs.untouched("requests of another account")
	if n := theirs.count(`SELECT count(*) FROM chatgpt_plan_consent_renewals WHERE task_id=$1`); n != 0 {
		t.Fatalf("renewal recorded for another owner's task: %d", n)
	}
}
