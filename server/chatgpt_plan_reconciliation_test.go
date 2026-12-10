package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/google/uuid"
)

func TestPlanActionReviewAuthentication(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx, cancel := context.WithCancel(t.Context())
	ledger, err := sandbox.OpenExecutionStore(filepath.Join(t.TempDir(), "runner.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	runner, err := sandbox.NewDurableRunnerServer("synthetic-runner-token", "test", nil, ledger)
	if err != nil {
		t.Fatal(err)
	}
	runnerHTTP := httptest.NewServer(runner.Handler())
	defer runnerHTTP.Close()
	previousExecutor := agent.CurrentSandboxExecutor()
	defer agent.SetSandboxExecutor(previousExecutor)
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir(), WithSandbox(sandbox.NewClient(runnerHTTP.URL, "synthetic-runner-token"), sandbox.ModeRequired))
	defer stopTestServer(t, s, cancel)
	s.applyPasswordVersion(1)
	token, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	c := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_p17_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(ctx, c); err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID)
	p := &db.ChatGPTPlanModelProfile{Name: "p17-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: c.ID, Model: "fixture"}
	if err := m.pg.SaveChatGPTPlanModelProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	task, err := m.pg.CreateTaskWithOptions("p17", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID)
	run := uuid.New()
	if err := m.pg.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 1, p.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := m.pg.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	store := m.pg.Exploration(task.ExplorationID)
	intent, err := store.AddIntent(map[string]any{"summary": "synthetic GET"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if token, err := store.ClaimIntentToken(intent, "worker"); err != nil || token == "" {
		t.Fatal(err)
	}
	if err := m.pg.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
		t.Fatal(err)
	}
	receipt, err := ledger.Reserve(ctx, fmt.Sprint(task.ID), fmt.Sprintf("plan-intent-%d", intent), sandbox.ExecRequest{Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pg.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, receipt.ID, receipt.RequestDigest, 1); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("/api/chatgpt-plan/tasks/%d/actions", task.ID)
	post := fmt.Sprintf("%s/%d/assessment", base, intent)
	request := func(method, path, body, bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{base, post} {
		if w := request(http.MethodGet, path, "", ""); w.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", path, w.Code)
		}
	}
	if w := request("GET", base, "", token); w.Code != 200 || !strings.Contains(w.Body.String(), `"lineage_complete":false`) || !strings.Contains(w.Body.String(), `"execution_state":"uncertain"`) || !strings.Contains(w.Body.String(), receipt.ID) || !strings.Contains(w.Body.String(), `"state":"reserved"`) {
		t.Fatalf("review %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{"outcome":"uncertain","justification":"x","actor":"other"}`, `{"outcome":"retry","justification":"x"}`, `{"outcome":"confirmed_completed","justification":" "}`} {
		if w := request("POST", post, body, token); w.Code != 400 {
			t.Fatalf("forgery accepted: %d %s", w.Code, w.Body.String())
		}
	}
	if w := request("POST", post, `{"outcome":"uncertain","justification":"target outcome cannot be established"}`, token); w.Code != 201 {
		t.Fatalf("assessment %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", post, `{"outcome":"confirmed_not_executed","justification":"repeat"}`, token); w.Code != 409 {
		t.Fatalf("repeat=%d", w.Code)
	}
	if w := request("GET", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/actions", task.ID+100000), "", token); w.Code != 403 {
		t.Fatalf("foreign=%d", w.Code)
	}
	if _, err := m.pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if w := request("GET", base, "", token); w.Code != 200 || !strings.Contains(w.Body.String(), receipt.ID) {
		t.Fatalf("lost owner review after account deletion: %d %s", w.Code, w.Body.String())
	}
	s.applyPasswordVersion(2)
	if w := request("POST", post, `{"outcome":"uncertain","justification":"stale session"}`, token); w.Code != 401 {
		t.Fatalf("revoked session=%d", w.Code)
	}
}
