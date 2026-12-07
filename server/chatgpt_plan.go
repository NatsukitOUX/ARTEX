package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/server/perm"
)

type planPendingAttempt struct {
	Attempt    chatgptplan.Attempt
	ExistingID int64
	Subject    string
}

func (s *Server) planOAuth() *chatgptplan.Client {
	if s.planClient != nil {
		return s.planClient
	}
	return chatgptplan.NewClient()
}
func (s *Server) registerChatGPTPlanRoutes(m *apiMux) {
	s.handle(m, "GET /api/chatgpt-plan/accounts", perm.Authenticated, s.chatgptPlanAccounts)
	s.handle(m, "POST /api/chatgpt-plan/start", perm.Authenticated, s.chatgptPlanStart)
	s.handle(m, "POST /api/chatgpt-plan/accounts/{id}/refresh", perm.Authenticated, s.chatgptPlanRefresh)
	s.handle(m, "POST /api/chatgpt-plan/accounts/{id}/probe", perm.Authenticated, s.chatgptPlanProbe)
	s.handle(m, "DELETE /api/chatgpt-plan/accounts/{id}", perm.Authenticated, s.chatgptPlanDisconnect)
}
func (s *Server) planDB(w http.ResponseWriter) *db.DB {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return nil
	}
	return s.m.pg
}
func (s *Server) chatgptPlanAccounts(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	accounts, err := pg.ListChatGPTPlanCredentials(r.Context())
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	type account struct {
		ID          int64     `json:"id"`
		ClientID    string    `json:"client_id"`
		Email       string    `json:"email"`
		PlanEnabled bool      `json:"plan_enabled"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
	out := make([]account, 0, len(accounts))
	for _, c := range accounts {
		out = append(out, account{c.ID, c.ClientID, c.Email, chatgptplan.HasScope(c.Scopes, chatgptplan.PlanScope), c.ExpiresAt})
	}
	writeJSON(w, 200, map[string]any{"accounts": out})
}
func planCallbackPort() (string, error) {
	p := os.Getenv("ARTEX_CHATGPT_CALLBACK_PORT")
	if p == "" {
		p = "8787"
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid ARTEX_CHATGPT_CALLBACK_PORT")
	}
	return strconv.Itoa(n), nil
}
func (s *Server) chatgptPlanStart(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	var body struct {
		CredentialID int64 `json:"credential_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, 400, "invalid request")
		return
	}
	var clientID, subject string
	if body.CredentialID != 0 {
		old, err := pg.ChatGPTPlanCredential(r.Context(), body.CredentialID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		if old == nil {
			writeErr(w, 404, "account not found")
			return
		}
		clientID, subject = old.ClientID, old.Subject
	}
	hostID, err := pg.ChatGPTPlanHostID(r.Context())
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	port, err := planCallbackPort()
	if err != nil {
		writeErr(w, 503, "callback port is invalid")
		return
	}
	uri := "http://127.0.0.1:" + port + "/auth/callback"
	a, authURL, err := s.planOAuth().Authorization(uri, hostID, clientID, "", "")
	if err != nil {
		writeErr(w, 503, "could not prepare OAuth request")
		return
	}
	s.planMu.Lock()
	if s.planPending == nil {
		s.planPending = map[string]planPendingAttempt{}
	}
	for key, v := range s.planPending {
		if time.Now().After(v.Attempt.ExpiresAt) {
			delete(s.planPending, key)
		}
	}
	if len(s.planPending) >= 32 {
		s.planMu.Unlock()
		writeErr(w, 429, "too many pending authorization attempts")
		return
	}
	s.planPending[a.State] = planPendingAttempt{a, body.CredentialID, subject}
	s.planMu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"authorization_url": authURL, "expires_at": a.ExpiresAt})
}
func (s *Server) chatgptPlanCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	port, err := planCallbackPort()
	if err != nil || r.Host != "127.0.0.1:"+port {
		http.Error(w, "Invalid callback host", 400)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	s.planMu.Lock()
	var p planPendingAttempt
	found := false
	for k, v := range s.planPending {
		if subtle.ConstantTimeCompare([]byte(k), []byte(state)) == 1 {
			p = v
			found = true
			delete(s.planPending, k)
			break
		}
	}
	defer s.planMu.Unlock()
	if !found || time.Now().After(p.Attempt.ExpiresAt) {
		http.Error(w, "Authorization attempt expired or invalid", 400)
		return
	}
	if q.Get("error") != "" {
		http.Error(w, "Authorization was not completed", 400)
		return
	}
	clientID := q.Get("client_id")
	if p.Attempt.New {
		if clientID == "" || clientID == "dynamic_agent_client" {
			http.Error(w, "Registration incomplete", 400)
			return
		}
	} else {
		if clientID != "" && clientID != p.Attempt.ClientID {
			http.Error(w, "Registration mismatch", 400)
			return
		}
		clientID = p.Attempt.ClientID
	}
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	tokens, identity, err := s.planOAuth().Exchange(ctx, p.Attempt, q.Get("code"), clientID)
	if err != nil {
		http.Error(w, "Authorization could not be verified", 400)
		return
	}
	if p.Subject != "" && p.Subject != identity.Subject {
		http.Error(w, "Account identity changed", 400)
		return
	}
	c := &db.ChatGPTPlanCredential{ClientID: clientID, Issuer: identity.Issuer, Subject: identity.Subject, Email: identity.Email, Scopes: tokens.Scope, AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken, IDToken: tokens.IDToken, TokenType: tokens.TokenType, ExpiresAt: time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)}
	if err := pg.SaveChatGPTPlanCredential(ctx, c); err != nil {
		http.Error(w, "Could not save authorization", 503)
		return
	}
	_, _ = w.Write([]byte("ChatGPT plan connected. Return to ARTEX."))
}
func planAccountID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid account ID")
	}
	return id, nil
}
func (s *Server) planCredential(w http.ResponseWriter, r *http.Request) (*db.DB, *db.ChatGPTPlanCredential) {
	pg := s.planDB(w)
	if pg == nil {
		return nil, nil
	}
	id, err := planAccountID(r)
	if err != nil {
		writeErr(w, 400, "invalid account ID")
		return nil, nil
	}
	c, err := pg.ChatGPTPlanCredential(r.Context(), id)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return nil, nil
	}
	if c == nil {
		writeErr(w, 404, "account not found")
		return nil, nil
	}
	return pg, c
}
func (s *Server) refreshPlanCredential(ctx context.Context, pg *db.DB, c *db.ChatGPTPlanCredential, force bool) error {
	return pg.WithChatGPTPlanCredentialLock(ctx, c.ID, func() error {
		latest, err := pg.ChatGPTPlanCredential(ctx, c.ID)
		if err != nil {
			return err
		}
		if latest == nil {
			return errors.New("account disconnected")
		}
		*c = *latest
		if !force && time.Until(c.ExpiresAt) > 2*time.Minute {
			return nil
		}
		tokens, err := s.planOAuth().Refresh(ctx, c.ClientID, c.RefreshToken)
		if err != nil {
			return err
		}
		if tokens.IDToken != "" {
			identity, err := s.planOAuth().VerifyIDToken(ctx, tokens.IDToken, c.ClientID, "")
			if err != nil {
				return err
			}
			if identity.Subject != c.Subject || identity.Issuer != c.Issuer {
				return errors.New("refreshed identity changed")
			}
			c.IDToken = tokens.IDToken
		}
		c.AccessToken = tokens.AccessToken
		c.RefreshToken = tokens.RefreshToken
		c.Scopes = tokens.Scope
		c.ExpiresAt = time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		ok, err := pg.ReplaceChatGPTPlanTokens(ctx, c)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("credential changed concurrently; reload and retry")
		}
		return nil
	})
}

func (s *Server) chatgptPlanRefresh(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg, c := s.planCredential(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.refreshPlanCredential(ctx, pg, c, true); err != nil {
		writeErr(w, 502, "Could not refresh ChatGPT plan session; reconnect may be required")
		return
	}
	writeJSON(w, 200, map[string]any{"expires_at": c.ExpiresAt, "plan_enabled": chatgptplan.HasScope(c.Scopes, chatgptplan.PlanScope)})
}
func (s *Server) chatgptPlanProbe(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg, c := s.planCredential(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	err := s.refreshPlanCredential(ctx, pg, c, false)
	if err != nil {
		writeErr(w, 502, "Could not refresh ChatGPT plan session; reconnect may be required")
		return
	}
	if !chatgptplan.HasScope(c.Scopes, chatgptplan.PlanScope) {
		writeErr(w, 403, "ChatGPT plan permission is not granted")
		return
	}
	if err := s.planOAuth().Probe(ctx, c.AccessToken); err != nil {
		writeErr(w, 502, "Standalone ChatGPT plan probe failed: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) chatgptPlanDisconnect(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg, c := s.planCredential(w, r)
	if c == nil {
		return
	}
	// Invalidate pending reauthorizations for this account before revocation.
	for key, p := range s.planPending {
		if p.ExistingID == c.ID {
			delete(s.planPending, key)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	confirmed := false
	err := pg.WithChatGPTPlanCredentialLock(ctx, c.ID, func() error {
		latest, err := pg.ChatGPTPlanCredential(ctx, c.ID)
		if err != nil {
			return err
		}
		if latest == nil {
			return nil
		}
		for attempt := 0; attempt < 3; attempt++ {
			if err := s.planOAuth().Revoke(ctx, latest.ClientID, latest.RefreshToken); err == nil {
				confirmed = true
				break
			}
			if attempt < 2 {
				select {
				case <-time.After(time.Duration(attempt+1) * 200 * time.Millisecond):
				case <-ctx.Done():
				}
			}
		}
		deleted, err := pg.DeleteChatGPTPlanCredential(ctx, latest.ID, latest.Revision)
		if err != nil {
			return err
		}
		if !deleted {
			return errors.New("credential changed concurrently")
		}
		return nil
	})
	if err != nil {
		writeErr(w, 503, "Could not remove local credential")
		return
	}
	writeJSON(w, 200, map[string]any{"disconnected": true, "remote_revocation_confirmed": confirmed})
}
