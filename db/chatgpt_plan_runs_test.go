package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestChatGPTPlanGuardedRunAuthorization(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	defer d.Close()
	ctx := context.Background()
	client := "oaiapp_fixture_" + uuid.NewString()
	c := &ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: client, Issuer: "https://auth.example", Subject: "fixture-subject", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "fixture-access", RefreshToken: "fixture-refresh", IDToken: "fixture-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := d.SaveChatGPTPlanCredential(ctx, c); err != nil {
		t.Fatal(err)
	}
	defer d.ExecContext(ctx, `DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID)
	p := &ChatGPTPlanModelProfile{Name: "fixture-" + uuid.NewString(), CredentialType: ChatGPTPlanOAuthCredentialType, AccountID: c.ID, Model: "fixture-model"}
	if err := d.SaveChatGPTPlanModelProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveChatGPTPlanCredential(ctx, &ChatGPTPlanCredential{OwnerSubject: "other", ClientID: client, Issuer: c.Issuer, Subject: c.Subject, Scopes: c.Scopes, AccessToken: "other-access", RefreshToken: "other-refresh", IDToken: "other-id", TokenType: "Bearer", ExpiresAt: c.ExpiresAt}); err == nil {
		t.Fatal("account ownership changed")
	}
	run := uuid.New()
	expires := time.Now().Add(time.Hour)
	for _, v := range []struct {
		actor   string
		consent bool
		scope   string
		profile int64
	}{{"other", true, ChatGPTPlanSyntheticScope, p.ID}, {"ARTEX", false, ChatGPTPlanSyntheticScope, p.ID}, {"ARTEX", true, "production", p.ID}, {"ARTEX", true, ChatGPTPlanSyntheticScope, p.ID + 999999}} {
		if err := d.AuthorizeChatGPTPlanRun(ctx, uuid.New(), v.actor, 3, v.profile, v.consent, v.scope, expires); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
			t.Fatalf("unauthorized grant accepted: %v", err)
		}
	}
	if err := d.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 3, p.ID, true, ChatGPTPlanSyntheticScope, expires); err != nil {
		t.Fatal(err)
	}
	if err := d.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 3, p.ID, true, ChatGPTPlanSyntheticScope, expires); err == nil {
		t.Fatal("consent replay accepted")
	}
	for _, who := range []struct {
		actor   string
		version int64
	}{{"other", 3}, {"ARTEX", 4}} {
		if _, err := d.ResolveChatGPTPlanRun(ctx, run, who.actor, who.version); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
			t.Fatalf("wrong principal or session accepted: %v", err)
		}
	}
	a, err := d.ResolveChatGPTPlanRun(ctx, run, "ARTEX", 3)
	if err != nil || a.AccountID != c.ID || a.Model != p.Model || a.Scope != ChatGPTPlanSyntheticScope {
		t.Fatalf("grant: %+v %v", a, err)
	}
	if _, err := d.ResolveChatGPTPlanTaskRun(ctx, run, 1, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("unbound run reached task: %v", err)
	}
	task, err := d.CreateTaskWithOptions("synthetic task", "local", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.ExecContext(ctx, `DELETE FROM tasks WHERE id=$1`, task.ID)
	if err := d.BindChatGPTPlanRunToTask(ctx, run, task.ID, "other", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("foreign task bind: %v", err)
	}
	if err := d.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 3); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("consent rebound: %v", err)
	}
	if _, err := d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID+1, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("wrong task used consent: %v", err)
	}
	if _, err := d.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 3); err != nil {
		t.Fatalf("bound task rejected: %v", err)
	}
	// A fresh database handle models process recovery: the task binding is
	// persisted and still requires the original principal and session.
	restarted, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "ARTEX", 3); err != nil {
		t.Fatalf("restart lost task authorization: %v", err)
	}
	if _, err := restarted.ResolveChatGPTPlanTaskRun(ctx, run, task.ID, "other", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("restart accepted another principal: %v", err)
	}
	if _, err := restarted.ResolveChatGPTPlanTaskRun(ctx, run, task.ID+1, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("restart accepted another task: %v", err)
	}
	if err := restarted.Close(); err != nil {
		t.Fatal(err)
	}
	// A runner dispatch is durable before the external action. A crashed worker
	// cannot be reclaimed from its transcript, even if its heartbeat expires.
	store := d.Exploration(task.ExplorationID)
	intentID, err := store.AddIntent(map[string]any{"summary": "isolated HTTP action"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if token, err := store.ClaimIntentToken(intentID, "worker"); err != nil || token == "" {
		t.Fatalf("claim intent: token=%q err=%v", token, err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID+1, intentID); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("foreign exploration marked an action: %v", err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID+1, task.ExplorationID, intentID); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("foreign run identity marked an action: %v", err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intentID); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intentID); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("repeated dispatch must require reconciliation: %v", err)
	}
	otherIntentID, err := store.AddIntent(map[string]any{"summary": "competing HTTP action"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	otherToken, err := store.ClaimIntentToken(otherIntentID, "worker-2")
	if err != nil || otherToken == "" {
		t.Fatalf("second claim=%q err=%v", otherToken, err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, otherIntentID); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("second intent dispatched across unresolved action: %v", err)
	}
	if err := store.SettleIntentClaim(otherIntentID, otherToken, "stopped"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE exploration_nodes SET last_heartbeat_at=now()-INTERVAL '3 minutes' WHERE id=$1`, intentID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ResetRunningIntents(); err != nil || n != 1 {
		t.Fatalf("recover action: n=%d err=%v", n, err)
	}
	if node, err := store.GetNode(intentID); err != nil || node.State != "paused" {
		t.Fatalf("uncertain intent=%+v err=%v", node, err)
	}
	if token, err := store.ClaimPausedIntentToken(intentID); err != nil || token != "" {
		t.Fatalf("replayed uncertain action: token=%q err=%v", token, err)
	}
	if held, err := d.HasUnreconciledChatGPTPlanAction(ctx, task.ID); err != nil || !held {
		t.Fatalf("reconciliation hold=%v err=%v", held, err)
	}
	reopened, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	if held, err := reopened.HasUnreconciledChatGPTPlanAction(ctx, task.ID); err != nil || !held {
		t.Fatalf("new process lost reconciliation hold=%v err=%v", held, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_model_profiles SET model='different-model' WHERE id=$1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResolveChatGPTPlanRun(ctx, run, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("changed profile accepted: %v", err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_model_profiles SET model=$1 WHERE id=$2`, p.Model, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_credentials SET scopes='openid' WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResolveChatGPTPlanRun(ctx, run, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("revoked entitlement accepted: %v", err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_credentials SET scopes=$1 WHERE id=$2`, c.Scopes, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_credentials SET owner_subject=NULL WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResolveChatGPTPlanRun(ctx, run, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("unowned account accepted: %v", err)
	}
	if err := d.AuthorizeChatGPTPlanRun(ctx, uuid.New(), "ARTEX", 3, p.ID, true, ChatGPTPlanSyntheticScope, expires); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("unowned account newly authorized: %v", err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_credentials SET owner_subject='ARTEX' WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokeChatGPTPlanRun(ctx, run, "other", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("foreign revoke: %v", err)
	}
	if err := d.RevokeChatGPTPlanRun(ctx, run, "ARTEX", 3); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResolveChatGPTPlanRun(ctx, run, "ARTEX", 3); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("revoked grant accepted: %v", err)
	}
}
