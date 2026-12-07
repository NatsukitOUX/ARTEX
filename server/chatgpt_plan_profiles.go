package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
)

var errPlanModelUnavailable = errors.New("model unavailable in account catalog")

func decodePlanBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		writeErr(w, 400, "invalid request")
		return false
	}
	return true
}

func planModelListed(models []chatgptplan.Model, model string) bool {
	for _, m := range models {
		if m.Slug == model {
			return true
		}
	}
	return false
}

func (s *Server) chatgptPlanProfiles(w http.ResponseWriter, r *http.Request) {
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	profiles, err := pg.ListChatGPTPlanModelProfiles(r.Context())
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	accounts, err := pg.ListChatGPTPlanAccounts(r.Context())
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	status := map[int64]string{}
	emails := map[int64]string{}
	for _, a := range accounts {
		emails[a.ID] = a.Email
		state := "reconnect_required"
		if a.Connected && a.Issuer == s.planOAuth().Endpoints.Issuer && a.Subject != "" && a.ClientID != "" && a.TokenType == "Bearer" {
			if chatgptplan.HasScope(a.Scopes, chatgptplan.PlanScope) && chatgptplan.HasScope(a.Scopes, "resource.invoke") {
				state = "connected"
			} else {
				state = "permission_missing"
			}
		}
		status[a.ID] = state
	}
	type view struct {
		db.ChatGPTPlanModelProfile
		Provider         string `json:"provider"`
		ConnectionStatus string `json:"connection_status"`
		AccountEmail     string `json:"account_email"`
	}
	out := make([]view, 0, len(profiles))
	for _, p := range profiles {
		state := status[p.AccountID]
		if state == "" {
			state = "account_missing"
		}
		out = append(out, view{p, "ChatGPT Plan", state, emails[p.AccountID]})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"profiles": out})
}

func (s *Server) chatgptPlanSaveProfile(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	var body struct {
		ID             int64  `json:"id"`
		Name           string `json:"name"`
		CredentialType string `json:"credential_type"`
		AccountID      int64  `json:"account_id"`
		Model          string `json:"model"`
	}
	if !decodePlanBody(w, r, &body) {
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.ID < 0 || body.CredentialType != db.ChatGPTPlanOAuthCredentialType || body.AccountID <= 0 || body.Name == "" || len(body.Name) > 120 || body.Model == "" || len(body.Model) > 128 {
		writeErr(w, 400, "invalid ChatGPT plan model profile")
		return
	}
	if body.ID > 0 {
		existing, err := pg.ChatGPTPlanModelProfile(r.Context(), body.ID)
		if err != nil {
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		if existing == nil {
			writeErr(w, 404, "profile not found")
			return
		}
	}
	credential, err := pg.ChatGPTPlanCredential(r.Context(), body.AccountID)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if credential == nil {
		writeErr(w, 404, "account not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := s.planModels(ctx, pg, credential)
	if err != nil {
		writePlanError(w, err)
		return
	}
	if !planModelListed(models, body.Model) {
		writeErr(w, 400, "Select a model from this account's current catalog")
		return
	}
	profile := &db.ChatGPTPlanModelProfile{ID: body.ID, Name: body.Name, CredentialType: body.CredentialType, AccountID: body.AccountID, Model: body.Model}
	if err := pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "profile not found")
			return
		}
		writeErr(w, 409, "Could not save ChatGPT plan model profile")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, profile)
}

func (s *Server) chatgptPlanDeleteProfile(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "invalid profile id")
		return
	}
	deleted, err := pg.DeleteChatGPTPlanModelProfile(r.Context(), id)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if !deleted {
		writeErr(w, 404, "profile not found")
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true})
}

func (s *Server) chatgptPlanTestProfile(w http.ResponseWriter, r *http.Request) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	pg := s.planDB(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "invalid profile id")
		return
	}
	var body struct {
		Consent bool `json:"consent"`
	}
	if !decodePlanBody(w, r, &body) {
		return
	}
	if !body.Consent {
		writeErr(w, 403, "Confirm ChatGPT plan usage for this local test")
		return
	}
	profile, err := pg.ChatGPTPlanModelProfile(r.Context(), id)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if profile == nil {
		writeErr(w, 404, "profile not found")
		return
	}
	credential, err := pg.ChatGPTPlanCredential(r.Context(), profile.AccountID)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if credential == nil {
		writePlanError(w, &chatgptplan.APIError{Kind: chatgptplan.KindAuthentication})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	result, err := s.planInfer(ctx, pg, credential, profile.Model)
	if errors.Is(err, errPlanModelUnavailable) {
		writeErr(w, 409, "Saved model is no longer in this account's catalog")
		return
	}
	if err != nil {
		writePlanError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}
