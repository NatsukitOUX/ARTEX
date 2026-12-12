package chatgptplan

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// ProductionProvider sends Norma requests to the documented ChatGPT plan
// Responses endpoint, https://api.openai.com/v1/responses, with the OAuth
// access token of one account. It shares its request builder and stream parser
// with CompatibilityProvider; what differs is fixed here:
//
//   - The endpoint is a constant. No configuration, environment variable or
//     caller can point it anywhere else. Tests reach a mock by replacing the
//     HTTP client's transport, never the URL.
//   - The credential is an OAuth access token from the account's token source.
//     A value that is an API key is refused before it is put in a request, and
//     the provider holds no other credential to fall back to: a failed plan
//     request ends the request. Nothing here can move a task to API-key
//     billing.
//   - Tools are admitted by the caller's table only. There are no fixture
//     defaults.
//   - Redirects are not followed, and there is no retry except the single
//     forced token refresh after a 401 that arrived before any stream data.
//
// The provider grants nothing by itself. Consent, task ownership, the request
// budget, tool approval and the sandbox are enforced by its callers, exactly
// as for the loopback provider.
type ProductionProvider struct {
	wire responsesWire
	http http.Client
}

var _ llm.Provider = (*ProductionProvider)(nil)

// ProductionNamespace is the one tool namespace of a production request.
const ProductionNamespace = "artex"

// productionRequestTimeout bounds one model request from first byte sent to
// the terminal stream event.
const productionRequestTimeout = 10 * time.Minute

type ProductionConfig struct {
	// HTTP replaces the default client. Only tests set it, to reach a mock
	// through a transport; the request URL stays the official endpoint.
	HTTP  *http.Client
	Grant PrototypeGrant
	Token PrototypeTokenSource
	// ClientID is the OAuth client the account's tokens were issued to. An
	// access token that names another client is refused.
	ClientID string
	// AdmitTool is the caller's admission table. Required.
	AdmitTool func(name string) bool
	// Shape, when set, receives the content-free shape of every response.
	Shape func(ResponseShape)
	// Resend is asked before the one second request that follows a 401 and
	// a token refresh; an error stops it. It is where the caller counts that
	// request. Without it the production provider does not send again.
	Resend func(context.Context) error
}

// NewProductionProvider checks the grant the same way the loopback provider
// does: an owner acting for themselves, explicit consent, and both plan-usage
// scopes among the scopes the account was actually granted.
func NewProductionProvider(c ProductionConfig) (*ProductionProvider, error) {
	g := c.Grant
	if g.AccountID <= 0 || g.OwnerSubject == "" || g.ActorSubject != g.OwnerSubject || !g.Consent || g.Model == "" || len(g.Model) > 128 || c.Token == nil || c.AdmitTool == nil || c.ClientID == "" {
		return nil, errors.New("production provider requires account ownership, explicit consent, a model, a token source and a tool admission table")
	}
	if !HasScope(g.Scopes, PlanScope) || !HasScope(g.Scopes, "resource.invoke") {
		return nil, &APIError{Kind: KindPermission, BodyShape: "plan_scope_not_granted"}
	}
	p := &ProductionProvider{}
	if c.HTTP != nil {
		p.http = *c.HTTP
	} else {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.ResponseHeaderTimeout = 2 * time.Minute
		p.http = http.Client{Transport: transport}
	}
	p.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	clientID := c.ClientID
	p.wire = responsesWire{
		endpoint: OfficialEndpoints().Responses,
		http:     &p.http,
		grant:    g,
		token:    c.Token,
		opts:     wireOptions{namespace: ProductionNamespace, description: "ARTEX task functions", admit: c.AdmitTool, explicitNonStrict: true, reasoning: true},
		checkToken: func(token string) error {
			return CheckPlanAccessToken(token, clientID, time.Now())
		},
		// Every exchange with the live route is in the panel log.
		observe: func(event string, status int, requestID string) {
			slog.Info("[plan-live] model request "+event, "endpoint", OfficialEndpoints().Responses, "model", g.Model, "account", g.AccountID, "status", status, "request_id", requestID)
		},
		shape:  c.Shape,
		resend: c.Resend, countedResend: true,
		// A 200 that is not an event stream: labels only, never header or body bytes.
		reject: func(rejected *APIError) {
			slog.Warn("[plan-live] model response rejected: "+rejected.BodyShape, "endpoint", OfficialEndpoints().Responses, "model", g.Model, "account", g.AccountID,
				"status", rejected.Status, "request_id", rejected.RequestID, "content_type_header", rejected.ContentTypeHeader,
				"media_type", rejected.MediaType, "body_format", rejected.BodyFormat, "stream_start", rejected.StreamStart)
		},
	}
	return p, nil
}

// Endpoint reports where the provider sends. It is always the official one.
func (p *ProductionProvider) Endpoint() string { return p.wire.endpoint }

func (p *ProductionProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		ctx, cancel := context.WithTimeout(ctx, productionRequestTimeout)
		defer cancel()
		for event, err := range streamResponses(ctx, req, &p.wire) {
			if !yield(event, err) {
				return
			}
		}
	}
}

// Complete uses the streaming transport: the plan route has no other.
func (p *ProductionProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for event, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", acc.Usage, err
		}
		acc.Add(event)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

// LooksLikeAPIKey reports whether a credential has the form of an OpenAI API
// key rather than an OAuth access token.
func LooksLikeAPIKey(v string) bool {
	return strings.HasPrefix(v, "sk-") || strings.HasPrefix(v, "sk_")
}

// CheckPlanAccessToken is the last local check before an access token is put
// in a plan request. An API key is always refused. When the token is a JWT its
// claims are read (not verified: OpenAI verifies its own token; this only
// stops a request ARTEX can already see is wrong) and must name the plan
// resource, this OAuth client, both plan-usage scopes and a time not yet
// passed. A token that is not a JWT is left to the stored grant, which the
// caller has checked.
func CheckPlanAccessToken(token, clientID string, now time.Time) error {
	if token == "" {
		return &APIError{Kind: KindAuthentication, BodyShape: "no_access_token"}
	}
	if LooksLikeAPIKey(token) {
		return &APIError{Kind: KindAuthentication, BodyShape: "api_key_refused"}
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims struct {
		Aud      json.RawMessage `json:"aud"`
		ClientID *string         `json:"client_id"`
		Scope    *string         `json:"scope"`
		Exp      *float64        `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}
	if claims.Scope != nil && (!HasScope(*claims.Scope, PlanScope) || !HasScope(*claims.Scope, "resource.invoke")) {
		return &APIError{Kind: KindPermission, BodyShape: "token_lacks_plan_scope"}
	}
	if claims.ClientID != nil && *claims.ClientID != clientID {
		return &APIError{Kind: KindAuthentication, BodyShape: "token_for_other_client"}
	}
	if len(claims.Aud) > 0 && string(claims.Aud) != "null" {
		var one string
		var many []string
		ok := false
		if json.Unmarshal(claims.Aud, &one) == nil {
			ok = one == Resource
		} else if json.Unmarshal(claims.Aud, &many) == nil {
			for _, a := range many {
				ok = ok || a == Resource
			}
		}
		if !ok {
			return &APIError{Kind: KindAuthentication, BodyShape: "token_for_other_resource"}
		}
	}
	// An expired token is not sent: the token source refreshes before expiry,
	// so this is a clock or storage fault, not something a request would fix.
	if claims.Exp != nil && now.Unix() >= int64(*claims.Exp) {
		return &APIError{Kind: KindAuthentication, BodyShape: "token_expired_locally"}
	}
	return nil
}
