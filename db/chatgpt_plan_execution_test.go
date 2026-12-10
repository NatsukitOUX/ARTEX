package db

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPlanRunnerAdmissionRechecksAndPreservesIdentity(t *testing.T) {
	for _, condition := range []string{"valid", "revoked", "held", "deleted_account", "wrong_intent", "missing_journal", "expired_token", "owner_changed", "contradictory_identity"} {
		t.Run(condition, func(t *testing.T) {
			d, task, intent, run, credential := planActionFixture(t)
			if condition != "missing_journal" {
				if err := d.MarkChatGPTPlanSandboxDispatch(t.Context(), task.ID, task.ID, task.ExplorationID, intent); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch condition {
			case "revoked":
				err = d.RevokeChatGPTPlanRun(t.Context(), run, "ARTEX", 1)
			case "held":
				err = d.HoldRecoveredChatGPTPlanTask(t.Context(), task.ID)
			case "deleted_account":
				_, err = d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, credential.ID)
			case "expired_token":
				_, err = d.Exec(`UPDATE chatgpt_plan_credentials SET expires_at=now()-interval '1 minute' WHERE id=$1`, credential.ID)
			case "owner_changed":
				_, err = d.Exec(`UPDATE chatgpt_plan_credentials SET owner_subject='other' WHERE id=$1`, credential.ID)
			case "contradictory_identity":
				_, err = d.Exec(`UPDATE chatgpt_plan_run_authorizations SET model='different' WHERE run_id=$1`, run)
			case "wrong_intent":
				intent++
			}
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			err = d.BindChatGPTPlanRunnerAdmission(t.Context(), task.ID, intent, id, strings.Repeat("a", 64), 1)
			if condition != "valid" {
				if !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
					t.Fatalf("accepted %s: %v", condition, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err = d.BindChatGPTPlanRunnerAdmission(t.Context(), task.ID, intent, uuid.NewString(), strings.Repeat("b", 64), 1); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
					t.Fatal(err)
				}
				if _, err = d.Exec(`UPDATE chatgpt_plan_runner_admissions SET request_digest=$1 WHERE task_id=$2`, strings.Repeat("b", 64), task.ID); err == nil {
					t.Fatal("mutable admission")
				}
				if _, err = d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, credential.ID); err != nil {
					t.Fatal(err)
				}
				got, err := d.ChatGPTPlanRunnerAdmission(t.Context(), task.ID, intent)
				if err != nil || got != id {
					t.Fatalf("lost admission: %s %v", got, err)
				}
			}
			guarded, err := d.IsChatGPTPlanTask(t.Context(), task.ID)
			if err != nil || !guarded {
				t.Fatalf("lost task classification: %v %v", guarded, err)
			}
			if _, err = d.Exec(`UPDATE chatgpt_plan_task_identity SET actor_subject='forged' WHERE task_id=$1`, task.ID); err == nil {
				t.Fatal("mutable owner")
			}
			if condition == "deleted_account" {
				if err = d.MarkChatGPTPlanSandboxDispatch(t.Context(), task.ID, task.ID, task.ExplorationID, intent); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
					t.Fatal("deleted account bypassed dispatch", err)
				}
				if err = d.HoldRecoveredChatGPTPlanTask(t.Context(), task.ID); err != nil {
					t.Fatal(err)
				}
				held, err := d.HasUnreconciledChatGPTPlanAction(t.Context(), task.ID)
				if err != nil || !held {
					t.Fatal("deleted account lost recovery hold")
				}
			}
		})
	}
}

func TestPlanRunnerAdmissionRejectsStaleSessionAndCrossTask(t *testing.T) {
	d, a, intentA, _, _ := planActionFixture(t)
	_, b, intentB, _, _ := planActionFixture(t)
	for _, v := range []struct {
		task   *Task
		intent int64
	}{{a, intentA}, {b, intentB}} {
		if err := d.MarkChatGPTPlanSandboxDispatch(t.Context(), v.task.ID, v.task.ID, v.task.ExplorationID, v.intent); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.NewString()
	digest := strings.Repeat("a", 64)
	if err := d.BindChatGPTPlanRunnerAdmission(t.Context(), a.ID, intentA, id, digest, 2); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatal("stale session accepted", err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(t.Context(), a.ID, intentA, id, digest, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(t.Context(), b.ID, intentB, id, digest, 1); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatal("cross-task runner ID accepted", err)
	}
	if err := d.BindChatGPTPlanRunnerAdmission(t.Context(), b.ID, intentA, uuid.NewString(), digest, 1); !errors.Is(err, ErrChatGPTPlanActionReconciliation) {
		t.Fatal("cross-task intent accepted", err)
	}
}
