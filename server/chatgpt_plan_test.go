package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/golang-jwt/jwt/v5"
)

func TestChatGPTPlanServerLifecycleWithMockOAuth(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.pg == nil {
		db.SkipNoPG(t)
	}
	s := New(context.Background(), m, t.TempDir(), t.TempDir(), t.TempDir())
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	nonce := ""
	responseMode := "success"
	refreshes, revokes, inferences := 0, 0, 0
	clientID := fmt.Sprintf("oaiapp_artex_test_%d", time.Now().UnixNano())
	var fake *httptest.Server
	fake = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/jwks":
			json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "k1", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		case "/token":
			r.ParseForm()
			if r.Form.Get("resource") != chatgptplan.Resource || r.Form.Get("client_id") != clientID {
				w.WriteHeader(400)
				return
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				refreshes++
				json.NewEncoder(w).Encode(chatgptplan.Tokens{AccessToken: "access-2", RefreshToken: "refresh-2", TokenType: "Bearer", ExpiresIn: 3600, Scope: chatgptplan.Scope})
				return
			}
			if r.Form.Get("code_verifier") == "" || r.Form.Get("redirect_uri") != "http://127.0.0.1:8787/auth/callback" {
				w.WriteHeader(400)
				return
			}
			id := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": fake.URL, "aud": clientID, "sub": "subject-1", "email": "person@example.com", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
			id.Header["kid"] = "k1"
			signed, _ := id.SignedString(key)
			json.NewEncoder(w).Encode(chatgptplan.Tokens{AccessToken: "access-1", RefreshToken: "refresh-1", IDToken: signed, TokenType: "Bearer", ExpiresIn: 3600, Scope: chatgptplan.Scope})
		case "/revoke":
			r.ParseForm()
			if r.Form.Get("token") != "refresh-2" {
				t.Error("unexpected form")
			}
			revokes++
		case "/models":
			if r.Header.Get("Authorization") != "Bearer access-2" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{"slug": "gpt-6.2-sol", "display_name": "GPT 6.2 Sol", "visibility": "list"}}})
		case "/responses":
			inferences++
			if r.Header.Get("Authorization") != "Bearer access-2" {
				t.Error("wrong probe token")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Request-Id", "req_mock")
			switch responseMode {
			case "quota":
				fmt.Fprint(w, `data: {"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`+"\n\n")
			case "refusal":
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"content":[{"type":"refusal","refusal":"No"}]}]}}`+"\n\n")
			default:
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer fake.Close()
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Authorize: fake.URL + "/authorize", Token: fake.URL + "/token", JWKS: fake.URL + "/jwks", Revoke: fake.URL + "/revoke", Models: fake.URL + "/models", Responses: fake.URL + "/responses", Issuer: fake.URL}, HTTP: &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	req := func(method, path, body string) *http.Request {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if i := strings.Index(path, "/api/chatgpt-plan/accounts/"); i >= 0 {
			id := strings.TrimPrefix(path[i:], "/api/chatgpt-plan/accounts/")
			id = strings.Split(id, "/")[0]
			r.SetPathValue("id", id)
		}
		return r
	}
	call := func(h http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, r)
		return rec
	}
	if rec := httptest.NewRecorder(); true {
		s.Handler().ServeHTTP(rec, req("GET", "/api/chatgpt-plan/accounts", ""))
		if rec.Code != 401 {
			t.Fatalf("account route needs ARTEX auth: %d", rec.Code)
		}
	}
	var before int
	if err := m.pg.QueryRow(`SELECT count(*) FROM llm_profiles`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	start := call(s.chatgptPlanStart, req("POST", "/api/chatgpt-plan/start", `{"credential_id":0}`))
	if start.Code != 200 {
		t.Fatalf("start: %d %s", start.Code, start.Body.String())
	}
	var started struct {
		AuthorizationURL string `json:"authorization_url"`
	}
	if err := json.Unmarshal(start.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	authURL, _ := url.Parse(started.AuthorizationURL)
	state := authURL.Query().Get("state")
	mu.Lock()
	nonce = authURL.Query().Get("nonce")
	mu.Unlock()
	callbackURL := "http://127.0.0.1:8787/auth/callback?code=code-1&state=" + url.QueryEscape(state) + "&client_id=" + url.QueryEscape(clientID)
	bad := call(s.chatgptPlanCallback, req("GET", strings.Replace(callbackURL, "127.0.0.1", "localhost", 1), ""))
	if bad.Code != 400 {
		t.Fatalf("bad callback host: %d", bad.Code)
	}
	done := call(s.chatgptPlanCallback, req("GET", callbackURL, ""))
	if done.Code != 200 {
		t.Fatalf("callback: %d %s", done.Code, done.Body.String())
	}
	replay := call(s.chatgptPlanCallback, req("GET", callbackURL, ""))
	if replay.Code != 400 {
		t.Fatalf("replayed callback: %d", replay.Code)
	}
	accounts := call(s.chatgptPlanAccounts, req("GET", "/api/chatgpt-plan/accounts", ""))
	if accounts.Code != 200 || !bytes.Contains(accounts.Body.Bytes(), []byte("person@example.com")) || bytes.Contains(accounts.Body.Bytes(), []byte("access-1")) {
		t.Fatalf("account status: %d %s", accounts.Code, accounts.Body.String())
	}
	var c db.ChatGPTPlanCredential
	if err := m.pg.QueryRow(`SELECT id,access_token FROM chatgpt_plan_credentials WHERE client_id=$1`, clientID).Scan(&c.ID, &c.AccessToken); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.AccessToken, "enc:v1:") {
		t.Fatal("access token not sealed")
	}
	path := fmt.Sprintf("/api/chatgpt-plan/accounts/%d", c.ID)
	refreshed := call(s.chatgptPlanRefresh, req("POST", path+"/refresh", ""))
	if refreshed.Code != 200 {
		t.Fatalf("refresh: %d %s", refreshed.Code, refreshed.Body.String())
	}
	models := call(s.chatgptPlanModels, req("GET", path+"/models", ""))
	if models.Code != 200 || !bytes.Contains(models.Body.Bytes(), []byte("gpt-6.2-sol")) {
		t.Fatalf("catalog: %d %s", models.Code, models.Body.String())
	}
	invalid := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"not-in-catalog"}`))
	if invalid.Code != 400 {
		t.Fatalf("unknown model accepted: %d", invalid.Code)
	}
	inference := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"gpt-6.2-sol"}`))
	if inference.Code != 200 || !bytes.Contains(inference.Body.Bytes(), []byte(`"exact_match":true`)) {
		t.Fatalf("inference: %d %s", inference.Code, inference.Body.String())
	}
	mu.Lock()
	responseMode = "quota"
	mu.Unlock()
	quota := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"gpt-6.2-sol"}`))
	if quota.Code != 429 || !bytes.Contains(quota.Body.Bytes(), []byte(`"kind":"quota_exhausted"`)) {
		t.Fatalf("quota: %d %s", quota.Code, quota.Body.String())
	}
	mu.Lock()
	responseMode = "refusal"
	mu.Unlock()
	refusal := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"gpt-6.2-sol"}`))
	if refusal.Code != 502 || !bytes.Contains(refusal.Body.Bytes(), []byte(`"kind":"refusal"`)) {
		t.Fatalf("refusal: %d %s", refusal.Code, refusal.Body.String())
	}
	disconnected := call(s.chatgptPlanDisconnect, req("DELETE", path, ""))
	if disconnected.Code != 200 || !bytes.Contains(disconnected.Body.Bytes(), []byte(`"remote_revocation_confirmed":true`)) {
		t.Fatalf("disconnect: %d %s", disconnected.Code, disconnected.Body.String())
	}
	mu.Lock()
	if refreshes != 1 || revokes != 1 || inferences != 3 {
		t.Errorf("mock calls: refresh=%d revoke=%d inference=%d", refreshes, revokes, inferences)
	}
	mu.Unlock()
	var after int
	if err := m.pg.QueryRow(`SELECT count(*) FROM llm_profiles`).Scan(&after); err != nil || before != after {
		t.Fatalf("API-key profiles changed: before=%d after=%d err=%v", before, after, err)
	}
	if c, err := m.pg.ChatGPTPlanCredential(context.Background(), c.ID); err != nil || c != nil {
		t.Fatalf("credential remained after disconnect: %+v %v", c, err)
	}
}

func TestChatGPTPlanTerminalRefreshRetainsRegistration(t *testing.T) {
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.pg == nil {
		db.SkipNoPG(t)
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"invalid_grant"}`)
	}))
	defer fake.Close()
	s := New(context.Background(), m, t.TempDir(), t.TempDir(), t.TempDir())
	s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example", Token: fake.URL + "/token"}, HTTP: &http.Client{Timeout: time.Second}}
	c := &db.ChatGPTPlanCredential{ClientID: fmt.Sprintf("oaiapp_terminal_%d", time.Now().UnixNano()), Issuer: "https://auth.example", Subject: "subject-1", Scopes: chatgptplan.Scope, AccessToken: "expired-access", RefreshToken: "expired-refresh", IDToken: "old-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(-time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID)
	r := httptest.NewRequest("GET", fmt.Sprintf("/api/chatgpt-plan/accounts/%d/models", c.ID), nil)
	r.SetPathValue("id", fmt.Sprint(c.ID))
	rec := httptest.NewRecorder()
	s.chatgptPlanModels(rec, r)
	if rec.Code != 502 || !bytes.Contains(rec.Body.Bytes(), []byte(`"kind":"authentication"`)) {
		t.Fatalf("terminal refresh: %d %s", rec.Code, rec.Body.String())
	}
	saved, err := m.pg.ChatGPTPlanCredential(context.Background(), c.ID)
	if err != nil || saved == nil || saved.ClientID != c.ClientID || saved.AccessToken != "" || saved.RefreshToken != "" {
		t.Fatalf("registration not retained without tokens: %+v %v", saved, err)
	}
	status := httptest.NewRecorder()
	s.chatgptPlanAccounts(status, httptest.NewRequest("GET", "/api/chatgpt-plan/accounts", nil))
	if status.Code != 200 || !bytes.Contains(status.Body.Bytes(), []byte(`"connected":false`)) || bytes.Contains(status.Body.Bytes(), []byte("expired-refresh")) {
		t.Fatalf("metadata leak: %d %s", status.Code, status.Body.String())
	}
	disconnectRequest := httptest.NewRequest("DELETE", fmt.Sprintf("/api/chatgpt-plan/accounts/%d", c.ID), nil)
	disconnectRequest.SetPathValue("id", fmt.Sprint(c.ID))
	disconnected := httptest.NewRecorder()
	s.chatgptPlanDisconnect(disconnected, disconnectRequest)
	if disconnected.Code != 200 || !bytes.Contains(disconnected.Body.Bytes(), []byte(`"remote_revocation_confirmed":false`)) {
		t.Fatalf("cleared credential disconnect: %d %s", disconnected.Code, disconnected.Body.String())
	}
}
