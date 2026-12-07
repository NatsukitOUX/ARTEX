// Package chatgptplan implements the documented Sign in with ChatGPT OSS OAuth
// flow. It has no dependency on ARTEX's autonomous LLM provider registry.
package chatgptplan

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const Scope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
const PlanScope = "chatgpt.tokens.use.direct"
const Resource = "https://api.openai.com/v1"

// Endpoints are fixed in production. Tests replace them with a mock server.
type Endpoints struct{ Authorize, Token, JWKS, Revoke, Responses, Issuer string }

func OfficialEndpoints() Endpoints {
	return Endpoints{
		Authorize: "https://auth.openai.com/api/accounts/authorize",
		Token:     "https://auth.openai.com/api/accounts/oauth/token",
		JWKS:      "https://auth.openai.com/.well-known/jwks.json",
		Revoke:    "https://auth.openai.com/api/accounts/oauth/revoke",
		Responses: "https://api.openai.com/v1/responses",
		Issuer:    "https://auth.openai.com",
	}
}

type Client struct {
	Endpoints Endpoints
	HTTP      *http.Client
}

func NewClient() *Client {
	return &Client{Endpoints: OfficialEndpoints(), HTTP: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type Attempt struct {
	State, Nonce, Verifier, RedirectURI, ClientID string
	New                                           bool
	ExpiresAt                                     time.Time
}

func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func HasScope(scopes, name string) bool {
	for _, s := range strings.Fields(scopes) {
		if s == name {
			return true
		}
	}
	return false
}

func (c *Client) Authorization(redirectURI, hostID, clientID, idTokenHint, email string) (Attempt, string, error) {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/auth/callback" || u.RawQuery != "" {
		return Attempt{}, "", errors.New("callback must be http://127.0.0.1:<port>/auth/callback")
	}
	if !strings.HasPrefix(hostID, "urn:uuid:") {
		return Attempt{}, "", errors.New("missing stable host ID")
	}
	a := Attempt{RedirectURI: redirectURI, ClientID: clientID, New: clientID == "", ExpiresAt: time.Now().Add(5 * time.Minute)}
	if a.New {
		a.ClientID = "dynamic_agent_client"
	}
	if a.State, err = randomString(32); err != nil {
		return a, "", err
	}
	if a.Nonce, err = randomString(32); err != nil {
		return a, "", err
	}
	if a.Verifier, err = randomString(32); err != nil {
		return a, "", err
	}
	q := url.Values{"client_id": {a.ClientID}, "ext_agent_host_id": {hostID}, "response_type": {"code"}, "redirect_uri": {redirectURI}, "scope": {Scope}, "resource": {Resource}, "state": {a.State}, "nonce": {a.Nonce}, "code_challenge_method": {"S256"}}
	challenge := sha256.Sum256([]byte(a.Verifier))
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	if a.New {
		q.Set("agent_name_hint", "ARTEX")
	} else {
		if idTokenHint != "" {
			q.Set("id_token_hint", idTokenHint)
		}
		if email != "" {
			q.Set("login_hint", email)
		}
	}
	return a, c.Endpoints.Authorize + "?" + q.Encode(), nil
}

type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}
type Identity struct{ Subject, Email, Issuer string }

func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("OAuth endpoint returned HTTP %d", resp.StatusCode)
	}
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
}
func (c *Client) Exchange(ctx context.Context, a Attempt, code, issuedClientID string) (Tokens, Identity, error) {
	if code == "" || issuedClientID == "" || issuedClientID == "dynamic_agent_client" || (!a.New && issuedClientID != a.ClientID) {
		return Tokens{}, Identity{}, errors.New("invalid OAuth callback")
	}
	var t Tokens
	err := c.postForm(ctx, c.Endpoints.Token, url.Values{"grant_type": {"authorization_code"}, "client_id": {issuedClientID}, "code": {code}, "code_verifier": {a.Verifier}, "redirect_uri": {a.RedirectURI}, "resource": {Resource}}, &t)
	if err != nil {
		return t, Identity{}, err
	}
	if err = validateTokens(t, true); err != nil {
		return t, Identity{}, err
	}
	identity, err := c.VerifyIDToken(ctx, t.IDToken, issuedClientID, a.Nonce)
	return t, identity, err
}
func validateTokens(t Tokens, requireID bool) error {
	if t.AccessToken == "" || t.RefreshToken == "" || t.TokenType != "Bearer" || t.ExpiresIn <= 0 || t.ExpiresIn > 86400 || !HasScope(t.Scope, PlanScope) || !HasScope(t.Scope, "resource.invoke") || (requireID && t.IDToken == "") {
		return errors.New("OAuth response lacks required tokens or ChatGPT plan permission")
	}
	return nil
}
func (c *Client) Refresh(ctx context.Context, clientID, refreshToken string) (Tokens, error) {
	var t Tokens
	err := c.postForm(ctx, c.Endpoints.Token, url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {refreshToken}, "resource": {Resource}}, &t)
	if err != nil {
		return t, err
	}
	return t, validateTokens(t, false)
}
func (c *Client) Revoke(ctx context.Context, clientID, refreshToken string) error {
	return c.postForm(ctx, c.Endpoints.Revoke, url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {clientID}}, nil)
}

func (c *Client) VerifyIDToken(ctx context.Context, raw, clientID, nonce string) (Identity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoints.JWKS, nil)
	if err != nil {
		return Identity{}, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Identity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Identity{}, fmt.Errorf("JWKS returned HTTP %d", resp.StatusCode)
	}
	// Explicit tags are required: JWK fields are lowercase, including kid.
	var keys struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&keys); err != nil {
		return Identity{}, err
	}
	claims := jwt.MapClaims{}
	parsed, err := jwt.NewParser(jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(c.Endpoints.Issuer), jwt.WithAudience(clientID), jwt.WithExpirationRequired()).ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("ID token has no key ID")
		}
		for _, k := range keys.Keys {
			if k.Kid != kid || k.Kty != "RSA" || (k.Alg != "" && k.Alg != "RS256") || (k.Use != "" && k.Use != "sig") {
				continue
			}
			nb, e1 := base64.RawURLEncoding.DecodeString(k.N)
			eb, e2 := base64.RawURLEncoding.DecodeString(k.E)
			if e1 != nil || e2 != nil || len(nb) < 256 || len(eb) == 0 || len(eb) > 4 {
				return nil, errors.New("invalid JWKS RSA key")
			}
			e := 0
			for _, v := range eb {
				e = e<<8 | int(v)
			}
			if e < 3 {
				return nil, errors.New("invalid JWKS exponent")
			}
			return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}, nil
		}
		return nil, errors.New("ID token signing key not found")
	})
	if err != nil || !parsed.Valid {
		return Identity{}, fmt.Errorf("invalid ID token: %w", err)
	}
	// OIDC permits an array audience; this public client accepts only its own
	// issued ID so a token for another client cannot be substituted.
	audOK := false
	switch aud := claims["aud"].(type) {
	case string:
		audOK = aud == clientID
	case []any:
		audOK = len(aud) == 1 && aud[0] == clientID
	}
	if !audOK {
		return Identity{}, errors.New("ID token audience mismatch")
	}
	gotNonce, _ := claims["nonce"].(string)
	if nonce != "" && subtle.ConstantTimeCompare([]byte(gotNonce), []byte(nonce)) != 1 {
		return Identity{}, errors.New("ID token nonce mismatch")
	}
	sub, _ := claims["sub"].(string)
	email, _ := claims["email"].(string)
	if sub == "" {
		return Identity{}, errors.New("ID token has no subject")
	}
	return Identity{Subject: sub, Email: email, Issuer: c.Endpoints.Issuer}, nil
}

// Probe performs only a fixed, harmless standalone Responses call. There are
// no tools, transcripts, user supplied prompts, or agent integration.
func (c *Client) Probe(ctx context.Context, accessToken string) error {
	body := strings.NewReader(`{"model":"gpt-6.2-sol","input":"Reply with the single word OK.","store":false,"stream":true,"max_output_tokens":16}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoints.Responses, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("standalone probe returned HTTP %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return errors.New("standalone probe returned no event stream")
	}
	scan := bufio.NewScanner(io.LimitReader(resp.Body, 2<<20))
	scan.Buffer(make([]byte, 4096), 1<<20)
	completed := false
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) != nil {
			continue
		}
		if event.Type == "response.failed" {
			return errors.New("standalone probe response failed")
		}
		if event.Type == "response.completed" {
			completed = true
			break
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if !completed {
		return errors.New("standalone probe ended without completion")
	}
	return nil
}
