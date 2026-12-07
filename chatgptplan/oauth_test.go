package chatgptplan

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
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

	"github.com/golang-jwt/jwt/v5"
)

type oauthMock struct {
	mu                                                                                           sync.Mutex
	nonce, subject, scope, receivedVerifier, receivedRedirect, receivedResource, receivedRefresh string
	revocations                                                                                  int
	probeAuth, probeBody                                                                         string
	key                                                                                          *rsa.PrivateKey
	server                                                                                       *httptest.Server
}

func newOAuthMock(t *testing.T) (*Client, *oauthMock) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	m := &oauthMock{key: key, subject: "subject-1", scope: Scope}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.URL.Path {
		case "/jwks":
			w.Header().Set("Content-Type", "application/json")
			e := big.NewInt(int64(key.E)).Bytes()
			json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "key-1", "alg": "RS256", "use": "sig", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(e)}}})
		case "/token":
			r.ParseForm()
			m.receivedResource = r.Form.Get("resource")
			if r.Form.Get("grant_type") == "authorization_code" {
				m.receivedVerifier = r.Form.Get("code_verifier")
				m.receivedRedirect = r.Form.Get("redirect_uri")
				id := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": m.server.URL, "aud": r.Form.Get("client_id"), "sub": m.subject, "email": "person@example.com", "nonce": m.nonce, "exp": time.Now().Add(time.Hour).Unix()})
				id.Header["kid"] = "key-1"
				signed, _ := id.SignedString(key)
				json.NewEncoder(w).Encode(Tokens{AccessToken: "access-1", RefreshToken: "refresh-1", IDToken: signed, TokenType: "Bearer", ExpiresIn: 3600, Scope: m.scope})
			} else {
				m.receivedRefresh = r.Form.Get("refresh_token")
				json.NewEncoder(w).Encode(Tokens{AccessToken: "access-2", RefreshToken: "refresh-2", TokenType: "Bearer", ExpiresIn: 3600, Scope: m.scope})
			}
		case "/revoke":
			r.ParseForm()
			if r.Form.Get("token_type_hint") != "refresh_token" {
				w.WriteHeader(400)
				return
			}
			m.revocations++
		case "/responses":
			m.probeAuth = r.Header.Get("Authorization")
			raw := make([]byte, 1024)
			n, _ := r.Body.Read(raw)
			m.probeBody = string(raw[:n])
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(m.server.Close)
	e := Endpoints{Authorize: m.server.URL + "/authorize", Token: m.server.URL + "/token", JWKS: m.server.URL + "/jwks", Revoke: m.server.URL + "/revoke", Responses: m.server.URL + "/responses", Issuer: m.server.URL}
	return &Client{Endpoints: e, HTTP: &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, m
}
func TestRegistrationPKCEIdentityRefreshRevokeAndProbe(t *testing.T) {
	client, m := newOAuthMock(t)
	ctx := context.Background()
	redirect := "http://127.0.0.1:8787/auth/callback"
	a, authURL, err := client.Authorization(redirect, "urn:uuid:11111111-1111-4111-8111-111111111111", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	q := u.Query()
	sum := sha256.Sum256([]byte(a.Verifier))
	for key, want := range map[string]string{"client_id": "dynamic_agent_client", "agent_name_hint": "ARTEX", "redirect_uri": redirect, "resource": Resource, "scope": Scope, "code_challenge_method": "S256", "code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "state": a.State, "nonce": a.Nonce} {
		if q.Get(key) != want {
			t.Errorf("%s=%q want %q", key, q.Get(key), want)
		}
	}
	m.mu.Lock()
	m.nonce = a.Nonce
	m.mu.Unlock()
	tokens, identity, err := client.Exchange(ctx, a, "code-1", "oaiapp_mock")
	if err != nil {
		t.Fatal(err)
	}
	if identity.Subject != "subject-1" || identity.Email != "person@example.com" || tokens.AccessToken != "access-1" {
		t.Fatalf("unexpected result: %+v %+v", identity, tokens)
	}
	if m.receivedVerifier != a.Verifier || m.receivedRedirect != redirect || m.receivedResource != Resource {
		t.Fatal("PKCE or callback binding lost in exchange")
	}
	refreshed, err := client.Refresh(ctx, "oaiapp_mock", tokens.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.RefreshToken != "refresh-2" || m.receivedRefresh != "refresh-1" {
		t.Fatal("refresh rotation failed")
	}
	if err := client.Probe(ctx, refreshed.AccessToken); err != nil {
		t.Fatal(err)
	}
	if m.probeAuth != "Bearer access-2" || !strings.Contains(m.probeBody, `"store":false`) || !strings.Contains(m.probeBody, `"stream":true`) || strings.Contains(m.probeBody, `"tools"`) {
		t.Fatal("probe was not restricted")
	}
	if err := client.Revoke(ctx, "oaiapp_mock", refreshed.RefreshToken); err != nil || m.revocations != 1 {
		t.Fatalf("revoke: %v", err)
	}
}
func TestOAuthRejectsWrongIdentityScopeAndCallback(t *testing.T) {
	c, m := newOAuthMock(t)
	if _, _, err := c.Authorization("http://localhost:8787/auth/callback", "urn:uuid:x", "", "", ""); err == nil {
		t.Fatal("localhost callback accepted")
	}
	a, _, err := c.Authorization("http://127.0.0.1:8787/auth/callback", "urn:uuid:x", "oaiapp_existing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Exchange(context.Background(), a, "code", "oaiapp_other"); err == nil {
		t.Fatal("changed client ID accepted")
	}
	m.mu.Lock()
	m.nonce = "wrong"
	m.mu.Unlock()
	if _, _, err := c.Exchange(context.Background(), a, "code", "oaiapp_existing"); err == nil {
		t.Fatal("wrong nonce accepted")
	}
	m.mu.Lock()
	m.nonce = a.Nonce
	m.scope = "openid profile email"
	m.mu.Unlock()
	if _, _, err := c.Exchange(context.Background(), a, "code", "oaiapp_existing"); err == nil {
		t.Fatal("missing plan scope accepted")
	}
	m.mu.Lock()
	m.scope = Scope
	m.subject = ""
	m.mu.Unlock()
	if _, _, err := c.Exchange(context.Background(), a, "code", "oaiapp_existing"); err == nil {
		t.Fatal("missing subject accepted")
	}
}
func TestProbeNeedsCompletedEvent(t *testing.T) {
	c, m := newOAuthMock(t)
	m.server.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.failed\"}\n\n")
	}))
	defer broken.Close()
	c.Endpoints.Responses = broken.URL
	if err := c.Probe(context.Background(), "access"); err == nil {
		t.Fatal("failed response accepted")
	}
}

func TestIDTokenRejectsIssuerAudienceExpiryNonceAndSignature(t *testing.T) {
	c, m := newOAuthMock(t)
	sign := func(key *rsa.PrivateKey, claims jwt.MapClaims) string {
		t.Helper()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "key-1"
		out, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	base := func() jwt.MapClaims {
		return jwt.MapClaims{"iss": m.server.URL, "aud": "oaiapp_mock", "sub": "sub-1", "nonce": "nonce-1", "exp": time.Now().Add(time.Hour).Unix()}
	}
	tests := []struct {
		name   string
		change func(jwt.MapClaims)
		nonce  string
	}{
		{"issuer", func(v jwt.MapClaims) { v["iss"] = "https://other.example" }, "nonce-1"},
		{"audience", func(v jwt.MapClaims) { v["aud"] = "oaiapp_other" }, "nonce-1"},
		{"multiple audiences", func(v jwt.MapClaims) { v["aud"] = []string{"oaiapp_mock", "oaiapp_other"} }, "nonce-1"},
		{"expiry", func(v jwt.MapClaims) { v["exp"] = time.Now().Add(-time.Hour).Unix() }, "nonce-1"},
		{"nonce", func(v jwt.MapClaims) {}, "wrong"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := base()
			tc.change(v)
			if _, err := c.VerifyIDToken(context.Background(), sign(m.key, v), "oaiapp_mock", tc.nonce); err == nil {
				t.Fatal("invalid ID token accepted")
			}
		})
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.VerifyIDToken(context.Background(), sign(other, base()), "oaiapp_mock", "nonce-1"); err == nil {
		t.Fatal("wrong signature accepted")
	}
	if id, err := c.VerifyIDToken(context.Background(), sign(m.key, base()), "oaiapp_mock", "nonce-1"); err != nil || id.Subject != "sub-1" {
		t.Fatalf("valid ID token rejected: %+v %v", id, err)
	}
}

func TestTokenEndpointRedirectIsNotFollowed(t *testing.T) {
	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetHits++; w.WriteHeader(200) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	c := NewClient()
	c.Endpoints.Token = redirect.URL
	if _, err := c.Refresh(context.Background(), "oaiapp_test", "refresh-secret"); err == nil || targetHits != 0 {
		t.Fatalf("token endpoint redirect followed: hits=%d err=%v", targetHits, err)
	}
}
