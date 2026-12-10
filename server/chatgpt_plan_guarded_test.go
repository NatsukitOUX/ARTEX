package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/google/uuid"
)

func TestChatGPTPlanGuardedLocalRunLifecycle(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.pg == nil {
		db.SkipNoPG(t)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	defer stopTestServer(t, s, cancel)
	s.applyPasswordVersion(1)
	token, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://artex.local/guarded-fixture", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	var requests atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer synthetic-access" {
			t.Error("wrong guarded request route or token")
		}
		var body struct {
			Store  bool  `json:"store"`
			Stream bool  `json:"stream"`
			Input  []any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Store || !body.Stream || len(body.Input) == 0 {
			t.Errorf("unsupported wire shape: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"output_tokens\":2}}}\n\n"))
	}))
	defer mock.Close()
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example"}}
	c := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_guard_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "synthetic-subject", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(req.Context(), c); err != nil {
		t.Fatal(err)
	}
	defer m.pg.ExecContext(context.Background(), `DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID)
	p := &db.ChatGPTPlanModelProfile{Name: "guard-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: c.ID, Model: "fixture-model"}
	if err := m.pg.SaveChatGPTPlanModelProfile(req.Context(), p); err != nil {
		t.Fatal(err)
	}
	run := uuid.New()
	if err := s.authorizeGuardedLocalRun(req, run, p.ID, false); !errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("missing consent accepted: %v", err)
	}
	if err := s.authorizeGuardedLocalRun(req, run, p.ID, true); err != nil {
		t.Fatal(err)
	}
	provider, err := s.guardedLocalPlanProvider(req, run, mock.URL+"/v1/responses")
	if err != nil {
		t.Fatal(err)
	}
	msg, _, _, err := provider.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("Say exactly OK.")}})
	if err != nil || msg.Text() != "OK" || requests.Load() != 1 {
		t.Fatalf("guarded response: %q %v requests=%d", msg.Text(), err, requests.Load())
	}
	if err := m.pg.RevokeChatGPTPlanRun(req.Context(), run, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = provider.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("Say exactly OK.")}})
	if !errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) || requests.Load() != 1 {
		t.Fatalf("revoked run reached model: %v requests=%d", err, requests.Load())
	}
	other := httptest.NewRequest(http.MethodPost, "http://artex.local/guarded-fixture", strings.NewReader(""))
	if _, err := s.guardedLocalPlanProvider(other, run, mock.URL+"/v1/responses"); !errors.Is(err, db.ErrChatGPTPlanRunUnauthorized) {
		t.Fatalf("unauthed run accepted: %v", err)
	}
}
