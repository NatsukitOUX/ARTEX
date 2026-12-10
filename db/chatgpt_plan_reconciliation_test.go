package db

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func planActionFixture(t *testing.T) (*DB, *Task, int64, uuid.UUID, *ChatGPTPlanCredential) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()
	c := &ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_p17_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := d.SaveChatGPTPlanCredential(ctx, c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID) })
	p := &ChatGPTPlanModelProfile{Name: "p17-" + uuid.NewString(), CredentialType: ChatGPTPlanOAuthCredentialType, AccountID: c.ID, Model: "fixture"}
	if err := d.SaveChatGPTPlanModelProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	task, err := d.CreateTaskWithOptions("p17", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID) })
	run := uuid.New()
	if err := d.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 1, p.ID, true, ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	store := d.Exploration(task.ExplorationID)
	intent, err := store.AddIntent(map[string]any{"summary": "synthetic GET"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if token, err := store.ClaimIntentToken(intent, "worker"); err != nil || token == "" {
		t.Fatalf("claim %q: %v", token, err)
	}
	return d, task, intent, run, c
}

func TestPlanActionAssessmentIsAuditableAndNeverReleasesHold(t *testing.T) {
	d, task, intent, run, _ := planActionFixture(t)
	ctx := t.Context()
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ChatGPTPlanActionReviews(ctx, task.ID, "other"); !errors.Is(err, ErrChatGPTPlanRunUnauthorized) {
		t.Fatal(err)
	}
	for _, v := range []struct{ actor, outcome, why string }{{"other", "confirmed_completed", "reason"}, {"ARTEX", "retry", "reason"}, {"ARTEX", "uncertain", " "}} {
		if err := d.AssessChatGPTPlanAction(ctx, task.ID, intent, v.actor, 1, v.outcome, v.why); err == nil {
			t.Fatalf("accepted %+v", v)
		}
	}
	// An operator may investigate a revoked run, but cannot execute it.
	if err := d.RevokeChatGPTPlanRun(ctx, run, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := d.AssessChatGPTPlanAction(ctx, task.ID, intent, "ARTEX", 1, "confirmed_not_executed", "checked isolated target operation counter")
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, ErrChatGPTPlanAssessmentConflict) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("winners=%d", winners.Load())
	}
	if _, err := d.Exec(`UPDATE chatgpt_plan_action_assessments SET outcome='confirmed_completed' WHERE task_id=$1`, task.ID); err == nil {
		t.Fatal("assessment was mutable")
	}
	rows, err := d.ChatGPTPlanActionReviews(ctx, task.ID, "ARTEX")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Assessment == nil || rows[0].Assessment.Actor != "ARTEX" || rows[0].Assessment.DecidedAt.IsZero() || rows[0].RetryAllowed || rows[0].ExecutionState != "uncertain" {
		t.Fatalf("review=%+v", rows)
	}
	if held, err := d.HasUnreconciledChatGPTPlanAction(ctx, task.ID); err != nil || !held {
		t.Fatalf("hold=%v %v", held, err)
	}
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err == nil {
		t.Fatal("assessment authorized replay")
	}
	var count int
	if err := d.QueryRow(`SELECT count(*) FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1`, task.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("original journal=%d %v", count, err)
	}
}

func TestPlanDispatchRechecksAuthorizationAndRecovery(t *testing.T) {
	for _, condition := range []string{"revoked", "expired_token", "owner_changed", "restart_before_dispatch"} {
		t.Run(condition, func(t *testing.T) {
			d, task, intent, run, c := planActionFixture(t)
			ctx := t.Context()
			var err error
			switch condition {
			case "revoked":
				err = d.RevokeChatGPTPlanRun(ctx, run, "ARTEX", 1)
			case "expired_token":
				_, err = d.Exec(`UPDATE chatgpt_plan_credentials SET expires_at=now()-interval '1 minute' WHERE id=$1`, c.ID)
			case "owner_changed":
				_, err = d.Exec(`UPDATE chatgpt_plan_credentials SET owner_subject='other' WHERE id=$1`, c.ID)
			case "restart_before_dispatch":
				err = d.HoldRecoveredChatGPTPlanTask(ctx, task.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
				t.Fatalf("dispatch=%v", err)
			}
			var count int
			if err := d.QueryRow(`SELECT count(*) FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1`, task.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("journal=%d %v", count, err)
			}
		})
	}
}

func TestPlanConcurrentDispatchHasOneWinner(t *testing.T) {
	d, task, intent, _, _ := planActionFixture(t)
	var wg sync.WaitGroup
	var winners atomic.Int32
	for range 12 {
		wg.Go(func() {
			err := d.MarkChatGPTPlanSandboxDispatch(t.Context(), task.ID, task.ID, task.ExplorationID, intent)
			if err == nil {
				winners.Add(1)
			} else if !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("dispatch winners=%d", winners.Load())
	}
}

func TestPlanRecoveryPreservesApprovalDecisions(t *testing.T) {
	d, task, _, _, _ := planActionFixture(t)
	for _, status := range []string{"pending", "denied", "allowed"} {
		t.Run(status, func(t *testing.T) {
			id, err := d.CreateInterceptPending(0, 0, fmt.Sprint(task.ID), "worker", "fixture_http_get", []byte(`{}`), "synthetic approval", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id)
			if status != "pending" {
				action := "deny"
				if status == "allowed" {
					action = "allow"
				}
				if _, err := d.ResolveInterceptBy(id, status, action, "human assessment", "human", "ARTEX", "local"); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.HoldRecoveredChatGPTPlanTask(t.Context(), task.ID); err != nil {
				t.Fatal(err)
			}
			got, err := d.GetInterceptDetail(id)
			if err != nil || got.Status != status {
				t.Fatalf("approval=%+v %v", got, err)
			}
			if held, err := d.HasUnreconciledChatGPTPlanAction(t.Context(), task.ID); err != nil || !held {
				t.Fatalf("hold=%v %v", held, err)
			}
		})
	}
}
