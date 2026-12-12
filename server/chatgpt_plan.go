package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/server/perm"
)

type planPendingAttempt struct {
	Attempt        chatgptplan.Attempt
	ExistingID     int64
	Subject        string
	Owner          string
	SessionVersion int64
	SessionExpires time.Time
}

func (s *Server) planOAuth() *chatgptplan.Client {
	if s.planClient != nil {
		return s.planClient
	}
	return chatgptplan.NewClient()
}
func (s *Server) registerChatGPTPlanRoutes(m *apiMux) {
	s.handle(m, "GET /api/chatgpt-plan/tasks/{id}/actions", perm.Authenticated, s.chatgptPlanActionReview)
	s.handle(m, "POST /api/chatgpt-plan/tasks/{id}/actions/{intent}/assessment", perm.Authenticated, s.chatgptPlanAssessAction)
	s.handle(m, "GET /api/chatgpt-plan/recovery/tasks", perm.Authenticated, s.chatgptPlanOperatorTasks)
	s.handle(m, "GET /api/chatgpt-plan/tasks/{id}/recovery", perm.Authenticated, s.chatgptPlanRecovery)
	s.handle(m, "POST /api/chatgpt-plan/tasks/{id}/recovery/resume", perm.Authenticated, s.chatgptPlanOperatorResume)
	s.handle(m, "POST /api/chatgpt-plan/tasks/{id}/recovery/retry", perm.Authenticated, s.chatgptPlanOperatorRetry)
	s.handle(m, "POST /api/chatgpt-plan/tasks/{id}/recovery/consent", perm.Authenticated, s.chatgptPlanRenewConsent)
	s.handle(m, "POST /api/chatgpt-plan/tasks/{id}/recovery/budget", perm.Authenticated, s.chatgptPlanExtendBudget)
	s.registerPlanValidationRoutes(m)
	s.registerPlanPilotRoutes(m)
	s.handle(m, "GET /api/chatgpt-plan/usage", perm.Authenticated, s.chatgptPlanUsage)
	s.handle(m, "GET /api/chatgpt-plan/accounts", perm.Authenticated, s.chatgptPlanAccounts)
	s.handle(m, "POST /api/chatgpt-plan/start", perm.Authenticated, s.chatgptPlanStart)
	s.handle(m, "POST /api/chatgpt-plan/accounts/{id}/refresh", perm.Authenticated, s.chatgptPlanRefresh)
	s.handle(m, "GET /api/chatgpt-plan/accounts/{id}/models", perm.Authenticated, s.chatgptPlanModels)
	s.handle(m, "POST /api/chatgpt-plan/accounts/{id}/infer", perm.Authenticated, s.chatgptPlanInfer)
	s.handle(m, "GET /api/chatgpt-plan/profiles", perm.Authenticated, s.chatgptPlanProfiles)
	s.handle(m, "POST /api/chatgpt-plan/profiles", perm.Authenticated, s.chatgptPlanSaveProfile)
	s.handle(m, "DELETE /api/chatgpt-plan/profiles/{id}", perm.Authenticated, s.chatgptPlanDeleteProfile)
	s.handle(m, "POST /api/chatgpt-plan/profiles/{id}/test", perm.Authenticated, s.chatgptPlanTestProfile)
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
	accounts, err := pg.ListChatGPTPlanAccounts(r.Context())
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	type account struct {
		ID               int64     `json:"id"`
		ClientID         string    `json:"client_id"`
		Email            string    `json:"email"`
		Connected        bool      `json:"connected"`
		IdentityVerified bool      `json:"identity_verified"`
		PlanEnabled      bool      `json:"plan_enabled"`
		ExpiresAt        time.Time `json:"expires_at"`
	}
	out := make([]account, 0, len(accounts))
	for _, c := range accounts {
		verified := c.Issuer == s.planOAuth().Endpoints.Issuer && c.Subject != "" && c.ClientID != "" && c.TokenType == "Bearer"
		enabled := verified && c.Connected && chatgptplan.HasScope(c.Scopes, chatgptplan.PlanScope) && chatgptplan.HasScope(c.Scopes, "resource.invoke")
		out = append(out, account{c.ID, c.ClientID, c.Email, c.Connected, verified, enabled, c.ExpiresAt})
	}
	w.Header().Set("Cache-Control", "no-store")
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
	owner := s.approver(r)
	if owner == "" {
		writeErr(w, 401, "valid ARTEX session required")
		return
	}
	claims, ok := parseSessionJWT(extractToken(r), s.jwtKey)
	if !ok || claims.ExpiresAt == nil || claims.Pwd != s.pwdVersion.Load() {
		writeErr(w, 401, "valid ARTEX session required")
		return
	}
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
		if old.OwnerSubject != "" && old.OwnerSubject != owner {
			writeErr(w, 403, "account belongs to another ARTEX user")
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
	s.planPending[a.State] = planPendingAttempt{Attempt: a, ExistingID: body.CredentialID, Subject: subject, Owner: owner, SessionVersion: claims.Pwd, SessionExpires: claims.ExpiresAt.Time}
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
	if p.Owner == "" || !time.Now().Before(p.SessionExpires) || p.SessionVersion != s.pwdVersion.Load() || s.pwdState.Load() != pwdReady {
		http.Error(w, "ARTEX session changed", 401)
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
	c := &db.ChatGPTPlanCredential{OwnerSubject: p.Owner, ClientID: clientID, Issuer: identity.Issuer, Subject: identity.Subject, Email: identity.Email, Scopes: tokens.Scope, AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken, IDToken: tokens.IDToken, TokenType: tokens.TokenType, ExpiresAt: time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)}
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
			return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication}
		}
		*c = *latest
		if err := s.requirePlanCredential(c); err != nil {
			return err
		}
		if !force && time.Until(c.ExpiresAt) > 2*time.Minute {
			return nil
		}
		tokens, err := s.planOAuth().Refresh(ctx, c.ClientID, c.RefreshToken)
		if err != nil {
			var oauthErr *chatgptplan.OAuthError
			if errors.As(err, &oauthErr) && oauthErr.TerminalRefresh() {
				cleared, clearErr := pg.ClearChatGPTPlanTokens(ctx, c.ID, c.Revision)
				if clearErr != nil {
					return clearErr
				}
				if !cleared {
					return errors.New("credential changed concurrently")
				}
				return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication, Status: oauthErr.Status, Code: oauthErr.Code}
			}
			return err
		}
		if tokens.IDToken != "" {
			identity, err := s.planOAuth().VerifyIDToken(ctx, tokens.IDToken, c.ClientID, "")
			if err != nil {
				return err
			}
			if identity.Subject != c.Subject || identity.Issuer != c.Issuer {
				return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication}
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
			return errors.New("credential changed concurrently")
		}
		return nil
	})
}
func (s *Server) requirePlanCredential(c *db.ChatGPTPlanCredential) error {
	if c.Issuer != s.planOAuth().Endpoints.Issuer || c.Subject == "" || c.ClientID == "" || c.TokenType != "Bearer" || c.AccessToken == "" || c.RefreshToken == "" {
		return &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication}
	}
	if !chatgptplan.HasScope(c.Scopes, chatgptplan.PlanScope) || !chatgptplan.HasScope(c.Scopes, "resource.invoke") {
		return &chatgptplan.APIError{Kind: chatgptplan.KindPermission}
	}
	return nil
}
func writePlanError(w http.ResponseWriter, err error) {
	var apiErr *chatgptplan.APIError
	if errors.As(err, &apiErr) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, apiErr.LocalStatus(), map[string]any{"error": apiErr.Error(), "kind": apiErr.Kind, "upstream_status": apiErr.Status, "code": apiErr.Code, "param": apiErr.Param, "request_id": apiErr.RequestID, "body_shape": apiErr.BodyShape, "media_type": apiErr.MediaType, "body_format": apiErr.BodyFormat, "content_type_header": apiErr.ContentTypeHeader, "stream_start": apiErr.StreamStart})
		return
	}
	writeErr(w, 502, "ChatGPT plan request failed; retry or reconnect if the problem persists")
}
func (s *Server) planModels(ctx context.Context, pg *db.DB, c *db.ChatGPTPlanCredential) ([]chatgptplan.Model, error) {
	if err := s.refreshPlanCredential(ctx, pg, c, false); err != nil {
		return nil, err
	}
	models, err := s.planOAuth().ListModels(ctx, c.AccessToken)
	var apiErr *chatgptplan.APIError
	if errors.As(err, &apiErr) && apiErr.Kind == chatgptplan.KindAuthentication {
		if err := s.refreshPlanCredential(ctx, pg, c, true); err != nil {
			return nil, err
		}
		return s.planOAuth().ListModels(ctx, c.AccessToken)
	}
	return models, err
}
func (s *Server) chatgptPlanModels(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg, c := s.planCredential(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := s.planModels(ctx, pg, c)
	if err != nil {
		writePlanError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"models": models})
}
func (s *Server) chatgptPlanInfer(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg, c := s.planCredential(w, r)
	if c == nil {
		return
	}
	var body struct {
		Model   string `json:"model"`
		Consent bool   `json:"consent"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeErr(w, 400, "invalid request")
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeErr(w, 400, "invalid request")
		return
	}
	if !body.Consent {
		writeErr(w, 403, "Confirm ChatGPT plan usage for this local test")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	result, err := s.planInfer(ctx, pg, c, body.Model)
	if errors.Is(err, errPlanModelUnavailable) {
		writeErr(w, 400, "Select a model from this account's current catalog")
		return
	}
	if err != nil {
		writePlanError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}
func (s *Server) planInfer(ctx context.Context, pg *db.DB, c *db.ChatGPTPlanCredential, modelName string) (chatgptplan.InferenceResult, error) {
	models, err := s.planModels(ctx, pg, c)
	if err != nil {
		return chatgptplan.InferenceResult{}, err
	}
	if !planModelListed(models, modelName) {
		return chatgptplan.InferenceResult{}, errPlanModelUnavailable
	}
	result, err := s.planOAuth().InferStandalone(ctx, c.AccessToken, modelName)
	var apiErr *chatgptplan.APIError
	if errors.As(err, &apiErr) && apiErr.Kind == chatgptplan.KindAuthentication && apiErr.Status == 401 {
		if refreshErr := s.refreshPlanCredential(ctx, pg, c, true); refreshErr != nil {
			return chatgptplan.InferenceResult{}, refreshErr
		}
		result, err = s.planOAuth().InferStandalone(ctx, c.AccessToken, modelName)
	}
	return result, err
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
		writePlanError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"expires_at": c.ExpiresAt, "plan_enabled": chatgptplan.HasScope(c.Scopes, chatgptplan.PlanScope)})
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
		if latest.RefreshToken != "" {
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
