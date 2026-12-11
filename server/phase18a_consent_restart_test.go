package server

import (
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/faultpoint"
)

// A guarded task is stopped after its action was approved and admitted, its
// panel dies, and the consent expires before anyone comes back to it. The new
// panel refuses to continue. The owner renews the consent; nothing else
// changes. The task then continues through the ordinary resume decision with
// the execution it had already reserved.
func TestPhase18AConsentRenewalAfterRestart(t *testing.T) {
	h := newP17eHarness(t)
	sc := h.scenario(t, "consent-renewal")
	p1 := sc.start(faultpoint.PlanAdmitted, "")
	sc.decide(p1, sc.waitApproval("pending"), true)
	sc.waitBarrier(p1)
	before := sc.snap()
	sc.kill(p1, "approved, before execution", before)
	task := sc.state().TaskID
	if _, err := h.pg.ExecContext(t.Context(), `UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE task_id=$1`, task); err != nil {
		t.Fatal(err)
	}
	identity := func() string {
		t.Helper()
		var s string
		if err := h.pg.QueryRowContext(t.Context(), `SELECT concat_ws('|',a.run_id,a.actor_subject,a.account_id,a.profile_id,a.model,a.consented_at,
 (SELECT string_agg(execution_id::text,',' ORDER BY execution_id) FROM chatgpt_plan_runner_admissions r WHERE r.task_id=a.task_id),
 (SELECT count(*) FROM chatgpt_plan_sandbox_dispatches j WHERE j.task_id=a.task_id))
 FROM chatgpt_plan_run_authorizations a WHERE a.task_id=$1`, task).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	owned := identity()

	p2 := sc.recover(p17eChildConfig{})
	if p2.ready.ProviderError == "" {
		t.Fatal("provider was handed out for expired consent")
	}
	r := sc.waitResume(p2, 1)
	if r.Error == "" || r.GenericError == "" || r.GenericError == "ACCEPTED" {
		t.Fatalf("resume with expired consent: %+v", r)
	}
	if v := sc.view(p2); v.Consent.State != "expired" || !v.ConsentRenewable || v.ResumeAvailable {
		t.Fatalf("recovery view with expired consent: %+v available=%v", v.Consent, v.ResumeAvailable)
	}
	t.Logf("[%s] pid %d with expired consent: provider refused (%s); resume refused (%s); ordinary resume refused (%s)", sc.name, p2.pid, p2.ready.ProviderError, r.Error, r.GenericError)

	code, body := sc.api(p2, "POST", sc.recoveryPath("/consent"), `{"consent":true,"justification":"held past the consent window; reviewed the reserved execution"}`)
	if code != 200 || !strings.Contains(body, `"outcome":"accepted"`) {
		t.Fatalf("consent renewal: %d %s", code, body)
	}
	t.Logf("[%s] consent renewed through panel pid %d: %s", sc.name, p2.pid, strings.TrimSpace(body))
	time.Sleep(2 * time.Second)
	mid := sc.snap()
	if mid.Hits != 0 || mid.Receipt != "reserved" || !mid.Hold || !mid.Paused || mid.MockCalls != before.MockCalls || mid.Dispatches != before.Dispatches {
		t.Fatalf("renewing consent moved the task: %s", mid)
	}
	if got := identity(); got != owned {
		t.Fatalf("renewal changed task or execution ownership:\n%s\n%s", owned, got)
	}
	if v := sc.view(p2); v.Consent.State != "current" || len(v.ConsentRenewals) != 1 {
		t.Fatalf("recovery view after renewal: %+v %+v", v.Consent, v.ConsentRenewals)
	}

	p := p2
	if sc.shipped() {
		// The shipped panel binds the provider on the resume decision itself.
		if code, body := sc.operatorResume(p2, "consent renewed"); code != 200 {
			t.Fatalf("resume after renewal: %d %s", code, body)
		}
	} else {
		// The test panel binds its provider once, at start.
		sc.stop(p2)
		p = sc.recover(p17eChildConfig{})
		sc.wantResumed(p, 1)
	}
	after := sc.wantCompleted(p)
	if len(after.Admissions) != 1 || after.Admissions[0] != before.Admissions[0] {
		t.Fatalf("execution %v replaced by %v", before.Admissions, after.Admissions)
	}
	if got := identity(); got != owned {
		t.Fatalf("ownership changed by completion:\n%s\n%s", owned, got)
	}
}
