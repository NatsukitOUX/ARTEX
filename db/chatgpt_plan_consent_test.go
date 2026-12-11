package db

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPlanConsentRenewalKeepsIdentityAndOwnership(t *testing.T) {
	d, task, _, run, cred := planActionFixture(t)
	ctx := t.Context()
	hour := func() time.Time { return time.Now().Add(time.Hour) }
	identity := func() string {
		t.Helper()
		var s string
		if err := d.QueryRow(`SELECT concat_ws('|',a.run_id,a.task_id,a.actor_subject,a.account_id,a.profile_id,a.model,a.authorization_scope,a.consented_at,
 i.run_id,i.actor_subject,i.account_id,i.profile_id,i.model,i.consented_at)
 FROM chatgpt_plan_run_authorizations a JOIN chatgpt_plan_task_identity i ON i.task_id=a.task_id WHERE a.task_id=$1`, task.ID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := identity()
	instance := uuid.New()
	claim, err := d.ClaimChatGPTPlanTask(ctx, task.ID, run, "ARTEX", 1, instance, "start")
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Release()

	unauthorized := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 1, false, "why", hour())
	unauthorized("no consent", err)
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 1, true, "  ", hour())
	unauthorized("no justification", err)
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "mallory", 1, true, "why", hour())
	unauthorized("another actor", err)
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID+100000, "ARTEX", 1, true, "why", hour())
	unauthorized("another task", err)
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 1, true, "why", time.Now().Add(25*time.Hour))
	unauthorized("too long", err)
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 1, true, "why", time.Now().Add(-time.Minute))
	unauthorized("in the past", err)
	// Not a way to shorten a live consent of the same session.
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 1, true, "why", time.Now().Add(time.Minute))
	unauthorized("shorter", err)
	if n := planCount(t, d, `SELECT count(*) FROM chatgpt_plan_consent_renewals WHERE task_id=$1`, task.ID); n != 0 {
		t.Fatalf("refused renewals were recorded: %d", n)
	}

	// Expired: every consent boundary refuses, the claim's process still owns the task.
	if _, err := d.Exec(`UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE run_id=$1`, run); err != nil {
		t.Fatal(err)
	}
	_, err = d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 1)
	unauthorized("expired consent still resolves", err)
	r, err := d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 1, true, "held overnight for review", hour())
	if err != nil {
		t.Fatal(err)
	}
	if r.RunID != run || r.PreviousSessionVersion != 1 || r.SessionVersion != 1 || !r.PreviousExpiresAt.Before(time.Now()) || !r.ExpiresAt.After(time.Now()) {
		t.Fatalf("renewal: %+v", r)
	}
	if _, err := d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 1); err != nil {
		t.Fatalf("renewed consent does not resolve: %v", err)
	}
	if got := identity(); got != before {
		t.Fatalf("identity changed:\n%s\n%s", before, got)
	}
	if err := claim.Alive(ctx); err != nil {
		t.Fatalf("renewal released the owner's claim: %v", err)
	}
	if owned, err := d.ChatGPTPlanTaskOwnedByLiveProcess(ctx, task.ID); err != nil || !owned {
		t.Fatalf("ownership after renewal: %v %v", owned, err)
	}
	if n := planCount(t, d, `SELECT count(*) FROM chatgpt_plan_resume_claims WHERE task_id=$1`, task.ID); n != 1 {
		t.Fatalf("renewal wrote a claim: %d", n)
	}

	// A new login session (password change) needs its own consent.
	_, err = d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 2)
	unauthorized("other session resolves", err)
	r2, err := d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 2, true, "signed in again", hour())
	if err != nil || r2.PreviousSessionVersion != 1 || r2.SessionVersion != 2 {
		t.Fatalf("session renewal: %+v %v", r2, err)
	}
	_, err = d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 1)
	unauthorized("old session still resolves", err)
	if _, err := d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 2); err != nil {
		t.Fatal(err)
	}
	list, err := d.ChatGPTPlanConsentRenewals(ctx, task.ID)
	if err != nil || len(list) != 2 || list[0].ID != r.ID || list[1].ID != r2.ID || list[0].Justification != "held overnight for review" {
		t.Fatalf("renewals: %+v %v", list, err)
	}

	// The record is append-only.
	if _, err := d.Exec(`UPDATE chatgpt_plan_consent_renewals SET justification='x' WHERE id=$1`, r.ID); err == nil {
		t.Fatal("renewal record was updated")
	}
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_consent_renewals WHERE id=$1`, r.ID); err == nil {
		t.Fatal("renewal record was deleted")
	}

	// An unusable credential is not renewed around.
	if _, err := d.Exec(`UPDATE chatgpt_plan_credentials SET owner_subject='someone-else' WHERE id=$1`, cred.ID); err != nil {
		t.Fatal(err)
	}
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 2, true, "why", time.Now().Add(2*time.Hour))
	unauthorized("credential owned by another subject", err)
	if _, err := d.Exec(`UPDATE chatgpt_plan_credentials SET owner_subject='ARTEX' WHERE id=$1`, cred.ID); err != nil {
		t.Fatal(err)
	}
	// A tampered authorization no longer matches the immutable task identity.
	if _, err := d.Exec(`UPDATE chatgpt_plan_run_authorizations SET model='different' WHERE run_id=$1`, run); err != nil {
		t.Fatal(err)
	}
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 2, true, "why", time.Now().Add(2*time.Hour))
	unauthorized("identity mismatch", err)
	if _, err := d.Exec(`UPDATE chatgpt_plan_run_authorizations SET model='fixture' WHERE run_id=$1`, run); err != nil {
		t.Fatal(err)
	}
	// Revocation is final.
	if err := d.RevokeChatGPTPlanRun(ctx, run, "ARTEX", 2); err != nil {
		t.Fatal(err)
	}
	_, err = d.RenewChatGPTPlanTaskConsent(ctx, task.ID, "ARTEX", 2, true, "why", time.Now().Add(2*time.Hour))
	unauthorized("revoked", err)
	if n := planCount(t, d, `SELECT count(*) FROM chatgpt_plan_consent_renewals WHERE task_id=$1`, task.ID); n != 2 {
		t.Fatalf("renewal count: %d", n)
	}
	// The record goes with its task.
	claim.Release()
	if _, err := d.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID); err != nil {
		t.Fatalf("task delete: %v", err)
	}
}

func planCount(t *testing.T, d *DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
