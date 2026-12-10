package server

import (
	"context"
	"errors"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/google/uuid"
)

// TestPhase16RestartHoldsUnacknowledgedAction reconstructs the panel server
// from its persisted task, consent, and intent state. This is a new Server and
// Manager in one Go process; it validates recovery logic, not an OS crash.
func TestPhase16RestartHoldsUnacknowledgedAction(t *testing.T) {
	skipWithoutDSN(t)
	root := t.TempDir()
	m, err := NewManager(root, "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := m.CreateTaskWithOptions("Uncertain sandbox action", "local", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	cred := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_phase16_recovery_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	profile := &db.ChatGPTPlanModelProfile{Name: "phase16-recovery-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture-model"}
	if err := m.pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	if err := m.pg.AuthorizeChatGPTPlanRun(ctx, runID, "ARTEX", 1, profile.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.BindChatGPTPlanRunToTask(ctx, runID, taskID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	intentID, err := task.Store.AddIntent(map[string]any{"summary": "one HTTP side effect"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if token, err := task.Store.ClaimIntentToken(intentID, "worker"); err != nil || token == "" {
		t.Fatalf("claim=%q err=%v", token, err)
	}
	if err := m.pg.MarkChatGPTPlanSandboxDispatch(ctx, taskID, taskID, task.ExpID, intentID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.ExecContext(ctx, `UPDATE exploration_nodes SET last_heartbeat_at=now()-INTERVAL '3 minutes' WHERE id=$1`, intentID); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := NewManager(root, "")
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	defer restarted.pg.ExecContext(context.Background(), `DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID)
	defer restarted.DeleteTask(task.ID, DeleteTaskOptions{})
	oldSetupOut := setupTokenOut
	setupTokenOut = io.Discard
	defer func() { setupTokenOut = oldSetupOut }()
	serverCtx, cancel := context.WithCancel(ctx)
	stub := &stubSandboxClient{health: sandbox.HealthResponse{OK: true, Docker: true}}
	previousExecutor := agent.CurrentSandboxExecutor()
	defer agent.SetSandboxExecutor(previousExecutor)
	s := New(serverCtx, restarted, t.TempDir(), root, t.TempDir(), WithSandbox(stub, sandbox.ModeRequired))
	defer stopTestServer(t, s, cancel)
	restored, ok := restarted.Task(task.ID)
	if !ok || !restored.lifecycleSnapshot().Paused || !s.engine.IsPaused(task.ID) {
		t.Fatalf("uncertain task resumed: task=%+v exists=%v", restored, ok)
	}
	node, err := restored.Store.GetNode(intentID)
	if err != nil || node.State != "paused" {
		t.Fatalf("uncertain intent=%+v err=%v", node, err)
	}
	if _, err := restarted.pg.ResolveChatGPTPlanTaskRun(ctx, runID, taskID, "ARTEX", 1); err != nil {
		t.Fatalf("restart lost consent ownership: %v", err)
	}
	if _, err := s.applyTaskControl(restored, "resume"); !errors.Is(err, db.ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("resume bypassed reconciliation: %v", err)
	}
	if _, err := s.admitTaskWhen(restored, "resume", false, false); !errors.Is(err, db.ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("task revival bypassed reconciliation: %v", err)
	}
	if token, err := restored.Store.ClaimPausedIntentToken(intentID); err != nil || token != "" {
		t.Fatalf("held action was reclaimed: token=%q err=%v", token, err)
	}
	stub.mu.Lock()
	execs := len(stub.execs)
	stub.mu.Unlock()
	if execs != 0 {
		t.Fatalf("recovery dispatched %d runner execs", execs)
	}
}
