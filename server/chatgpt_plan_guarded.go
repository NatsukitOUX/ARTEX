package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/llm"
	"github.com/google/uuid"
)

// authorizeGuardedLocalRun records the precise local-only scope after the
// caller obtains explicit per-run consent from the authenticated ARTEX user.
// It is intentionally not an HTTP endpoint or a task-selector option.
func (s *Server) authorizeGuardedLocalRun(r *http.Request, runID uuid.UUID, profileID int64, consent bool) error {
	actor := s.approver(r)
	if actor == "" || s.m == nil || s.m.pg == nil {
		return db.ErrChatGPTPlanRunUnauthorized
	}
	return s.m.pg.AuthorizeChatGPTPlanRun(r.Context(), runID, actor, s.pwdVersion.Load(), profileID, consent, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour))
}

// guardedLocalPlanProvider is an internal, mock-only seam. There is deliberately
// no route or task-engine registration for it. A caller must first persist a
// per-run consent with AuthorizeChatGPTPlanRun after authenticating the user.
func (s *Server) guardedLocalPlanProvider(r *http.Request, runID uuid.UUID, mockResponsesURL string) (*chatgptplan.CompatibilityProvider, error) {
	return s.guardedLocalPlanProviderForFixture(r, runID, mockResponsesURL, false)
}

// guardedLocalPlanProviderForFixture admits the small graph-tool fixture set
// only for in-process, loopback tests. No HTTP task route invokes it.
func (s *Server) guardedLocalPlanProviderForFixture(r *http.Request, runID uuid.UUID, mockResponsesURL string, graphFixture bool) (*chatgptplan.CompatibilityProvider, error) {
	return s.guardedLocalPlanBaseProvider(r, runID, 0, mockResponsesURL, graphFixture)
}

// guardedLocalPlanProviderForTaskFixture requires an exact persisted task
// binding when taskID is nonzero. It has no production HTTP or task route.
//
// The provider of a task is only ever handed out to the process that owns the
// task exclusively, and only wrapped in the task's continuation journal: every
// model response that requests a tool is stored before the agent loop sees it,
// and a stored response is replayed instead of asking the model again while
// one of its calls has no result.
func (s *Server) guardedLocalPlanProviderForTaskFixture(r *http.Request, runID uuid.UUID, taskID int64, mockResponsesURL string, graphFixture bool) (llm.Provider, error) {
	provider, err := s.guardedLocalPlanBaseProvider(r, runID, taskID, mockResponsesURL, graphFixture)
	if err != nil {
		return nil, err
	}
	if taskID == 0 {
		return provider, nil
	}
	own, err := s.ownGuardedPlanTask(r.Context(), runID, taskID, s.approver(r), s.pwdVersion.Load())
	if err != nil {
		return nil, err
	}
	s.planOwned.mu.Lock()
	own.provider = true
	s.planOwned.mu.Unlock()
	return own.cont.Provider(provider), nil
}

func (s *Server) guardedLocalPlanBaseProvider(r *http.Request, runID uuid.UUID, taskID int64, mockResponsesURL string, graphFixture bool) (*chatgptplan.CompatibilityProvider, error) {
	actor := s.approver(r)
	if actor == "" || s.m == nil || s.m.pg == nil {
		return nil, db.ErrChatGPTPlanRunUnauthorized
	}
	pg := s.m.pg
	version := s.pwdVersion.Load()
	resolveRun := func(ctx context.Context) (*db.ChatGPTPlanRunAuthorization, error) {
		if taskID != 0 {
			return pg.ResolveChatGPTPlanTaskRun(ctx, runID, taskID, actor, version)
		}
		return pg.ResolveChatGPTPlanRun(ctx, runID, actor, version)
	}
	a, err := resolveRun(r.Context())
	if err != nil {
		return nil, err
	}
	sessionToken := extractToken(r)
	resolveToken := func(ctx context.Context, accountID int64, force bool) (string, error) {
		if taskID != 0 {
			scope, ok := intercept.TargetScopeFromContext(ctx)
			if !ok || scope.TaskID != strconv.FormatInt(taskID, 10) || scope.Enabled == nil || !scope.Enabled() {
				return "", db.ErrChatGPTPlanRunUnauthorized
			}
		}
		if !s.sessionOK(sessionToken) || s.pwdVersion.Load() != version {
			return "", db.ErrChatGPTPlanRunUnauthorized
		}
		current, err := resolveRun(ctx)
		if err != nil {
			return "", err
		}
		if current.AccountID != accountID || current.ProfileID != a.ProfileID || current.Model != a.Model {
			return "", db.ErrChatGPTPlanRunUnauthorized
		}
		credential, err := pg.ChatGPTPlanCredential(ctx, accountID)
		if err != nil {
			return "", err
		}
		if credential == nil || credential.OwnerSubject != actor {
			return "", db.ErrChatGPTPlanRunUnauthorized
		}
		if err := s.refreshPlanCredential(ctx, pg, credential, force); err != nil {
			return "", err
		}
		if _, err := resolveRun(ctx); err != nil {
			return "", err
		}
		return credential.AccessToken, nil
	}
	return chatgptplan.NewCompatibilityProvider(chatgptplan.CompatibilityConfig{
		ResponsesURL:      mockResponsesURL,
		LocalGraphFixture: graphFixture,
		AdmitTool:         s.planAdmitTool,
		Grant:             chatgptplan.PrototypeGrant{AccountID: a.AccountID, OwnerSubject: actor, ActorSubject: actor, Consent: true, Scopes: "resource.invoke " + chatgptplan.PlanScope, Model: a.Model},
		Token:             resolveToken,
	})
}
