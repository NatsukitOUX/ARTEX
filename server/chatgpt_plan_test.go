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
	ctx, cancel := context.WithCancel(t.Context())
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	defer stopTestServer(t, s, cancel)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	nonce := ""
	responseMode := "success"
	modelVisible := true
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
			visibility := "hidden"
			if modelVisible {
				visibility = "list"
			}
			json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{"slug": "gpt-6.2-sol", "display_name": "GPT 6.2 Sol", "visibility": visibility}}})
		case "/responses":
			inferences++
			if r.Header.Get("Authorization") != "Bearer access-2" {
				t.Error("wrong probe token")
			}
			var requestBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Error(err)
			}
			input, ok := requestBody["input"].([]any)
			if len(requestBody) != 4 || requestBody["store"] != false || requestBody["stream"] != true ||
				requestBody["model"] != "gpt-6.2-sol" || !ok || len(input) != 1 ||
				input[0].(map[string]any)["content"] != chatgptplan.StandalonePrompt {
				t.Error("profile request differs from the supported fixed Responses shape")
			}
			if responseMode == "authentication" {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"error":{"code":"invalid_token"}}`)
				return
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
	var authToken string
	req := func(method, path, body string) *http.Request {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if authToken != "" {
			r.Header.Set("Authorization", "Bearer "+authToken)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if i := strings.Index(path, "/api/chatgpt-plan/accounts/"); i >= 0 {
			id := strings.TrimPrefix(path[i:], "/api/chatgpt-plan/accounts/")
			id = strings.Split(id, "/")[0]
			r.SetPathValue("id", id)
		}
		if i := strings.Index(path, "/api/chatgpt-plan/profiles/"); i >= 0 {
			id := strings.TrimPrefix(path[i:], "/api/chatgpt-plan/profiles/")
			r.SetPathValue("id", strings.Split(id, "/")[0])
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
		profileAuth := httptest.NewRecorder()
		s.Handler().ServeHTTP(profileAuth, req("GET", "/api/chatgpt-plan/profiles", ""))
		if profileAuth.Code != 401 {
			t.Fatalf("profile route needs ARTEX auth: %d", profileAuth.Code)
		}
	}
	s.applyPasswordVersion(1)
	authToken, err = signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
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
	var owner string
	if err := m.pg.QueryRow(`SELECT id,access_token,COALESCE(owner_subject,'') FROM chatgpt_plan_credentials WHERE client_id=$1`, clientID).Scan(&c.ID, &c.AccessToken, &owner); err != nil {
		t.Fatal(err)
	}
	if owner != "ARTEX" {
		t.Fatalf("OAuth account owner = %q", owner)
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
	noConsent := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"gpt-6.2-sol"}`))
	if noConsent.Code != 403 {
		t.Fatalf("standalone inference without consent: %d", noConsent.Code)
	}
	invalid := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"not-in-catalog","consent":true}`))
	if invalid.Code != 400 {
		t.Fatalf("unknown model accepted: %d", invalid.Code)
	}
	inference := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"gpt-6.2-sol","consent":true}`))
	if inference.Code != 200 || !bytes.Contains(inference.Body.Bytes(), []byte(`"exact_match":true`)) {
		t.Fatalf("inference: %d %s", inference.Code, inference.Body.String())
	}
	profileBody := fmt.Sprintf(`{"name":"synthetic local profile","credential_type":"chatgpt_plan_oauth","account_id":%d,"model":"gpt-6.2-sol"}`, c.ID)
	profileSaved := call(s.chatgptPlanSaveProfile, req("POST", "/api/chatgpt-plan/profiles", profileBody))
	if profileSaved.Code != 200 {
		t.Fatalf("profile save: %d %s", profileSaved.Code, profileSaved.Body.String())
	}
	var savedProfile db.ChatGPTPlanModelProfile
	if err := json.Unmarshal(profileSaved.Body.Bytes(), &savedProfile); err != nil || savedProfile.ID <= 0 {
		t.Fatalf("profile response: %+v %v", savedProfile, err)
	}
	profilePath := fmt.Sprintf("/api/chatgpt-plan/profiles/%d", savedProfile.ID)
	updatedBody := fmt.Sprintf(`{"id":%d,"name":"updated synthetic profile","credential_type":"chatgpt_plan_oauth","account_id":%d,"model":"gpt-6.2-sol"}`, savedProfile.ID, c.ID)
	updated := call(s.chatgptPlanSaveProfile, req("POST", "/api/chatgpt-plan/profiles", updatedBody))
	if updated.Code != 200 || !bytes.Contains(updated.Body.Bytes(), []byte("updated synthetic profile")) {
		t.Fatalf("profile update: %d %s", updated.Code, updated.Body.String())
	}
	secondBody := fmt.Sprintf(`{"name":"disposable synthetic profile","credential_type":"chatgpt_plan_oauth","account_id":%d,"model":"gpt-6.2-sol"}`, c.ID)
	second := call(s.chatgptPlanSaveProfile, req("POST", "/api/chatgpt-plan/profiles", secondBody))
	var disposable db.ChatGPTPlanModelProfile
	if second.Code != 200 || json.Unmarshal(second.Body.Bytes(), &disposable) != nil {
		t.Fatalf("second profile: %d %s", second.Code, second.Body.String())
	}
	deletePath := fmt.Sprintf("/api/chatgpt-plan/profiles/%d", disposable.ID)
	deleted := call(s.chatgptPlanDeleteProfile, req("DELETE", deletePath, ""))
	if deleted.Code != 200 {
		t.Fatalf("profile delete: %d %s", deleted.Code, deleted.Body.String())
	}
	listed := call(s.chatgptPlanProfiles, req("GET", "/api/chatgpt-plan/profiles", ""))
	if listed.Code != 200 || !bytes.Contains(listed.Body.Bytes(), []byte(`"connection_status":"connected"`)) ||
		!bytes.Contains(listed.Body.Bytes(), []byte(`"credential_type":"chatgpt_plan_oauth"`)) ||
		bytes.Contains(listed.Body.Bytes(), []byte("access-2")) {
		t.Fatalf("profile list: %d %s", listed.Code, listed.Body.String())
	}
	profileNoConsent := call(s.chatgptPlanTestProfile, req("POST", profilePath+"/test", `{"consent":false}`))
	if profileNoConsent.Code != 403 {
		t.Fatalf("profile test without consent: %d", profileNoConsent.Code)
	}
	if _, err := m.pg.Exec(`UPDATE chatgpt_plan_credentials SET expires_at=now()-interval '1 minute' WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	profileTest := call(s.chatgptPlanTestProfile, req("POST", profilePath+"/test", `{"consent":true}`))
	if profileTest.Code != 200 || !bytes.Contains(profileTest.Body.Bytes(), []byte(`"exact_match":true`)) {
		t.Fatalf("profile test: %d %s", profileTest.Code, profileTest.Body.String())
	}
	mu.Lock()
	modelVisible = false
	mu.Unlock()
	staleModel := call(s.chatgptPlanTestProfile, req("POST", profilePath+"/test", `{"consent":true}`))
	if staleModel.Code != 409 {
		t.Fatalf("removed model accepted: %d %s", staleModel.Code, staleModel.Body.String())
	}
	mu.Lock()
	modelVisible = true
	responseMode = "authentication"
	mu.Unlock()
	authFailure := call(s.chatgptPlanTestProfile, req("POST", profilePath+"/test", `{"consent":true}`))
	if authFailure.Code != 502 || !bytes.Contains(authFailure.Body.Bytes(), []byte(`"kind":"authentication"`)) {
		t.Fatalf("profile authentication failure: %d %s", authFailure.Code, authFailure.Body.String())
	}
	mu.Lock()
	responseMode = "quota"
	mu.Unlock()
	quota := call(s.chatgptPlanTestProfile, req("POST", profilePath+"/test", `{"consent":true}`))
	if quota.Code != 429 || !bytes.Contains(quota.Body.Bytes(), []byte(`"kind":"quota_exhausted"`)) {
		t.Fatalf("quota: %d %s", quota.Code, quota.Body.String())
	}
	mu.Lock()
	responseMode = "refusal"
	mu.Unlock()
	refusal := call(s.chatgptPlanInfer, req("POST", path+"/infer", `{"model":"gpt-6.2-sol","consent":true}`))
	if refusal.Code != 502 || !bytes.Contains(refusal.Body.Bytes(), []byte(`"kind":"refusal"`)) {
		t.Fatalf("refusal: %d %s", refusal.Code, refusal.Body.String())
	}
	disconnected := call(s.chatgptPlanDisconnect, req("DELETE", path, ""))
	if disconnected.Code != 200 || !bytes.Contains(disconnected.Body.Bytes(), []byte(`"remote_revocation_confirmed":true`)) {
		t.Fatalf("disconnect: %d %s", disconnected.Code, disconnected.Body.String())
	}
	mu.Lock()
	if refreshes != 3 || revokes != 1 || inferences != 6 {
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
	if p, err := m.pg.ChatGPTPlanModelProfile(context.Background(), savedProfile.ID); err != nil || p != nil {
		t.Fatalf("profile remained after account disconnect: %+v %v", p, err)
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
	ctx, cancel := context.WithCancel(t.Context())
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	defer stopTestServer(t, s, cancel)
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
