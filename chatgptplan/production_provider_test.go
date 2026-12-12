package chatgptplan

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// mockPlanRoute stands in for api.openai.com. The provider is never told about
// it: the transport below carries requests addressed to the official endpoint
// to this server, and fails the test for a request addressed anywhere else.
type mockPlanRoute struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	requests []capturedPlanRequest
}

type capturedPlanRequest struct {
	Header http.Header
	Body   map[string]any
	Raw    string
}

type officialOnlyTransport struct {
	t      *testing.T
	target *url.URL
	inner  http.RoundTripper
	other  *atomic.Int32
}

func (o officialOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != "https://api.openai.com/v1/responses" || r.Method != http.MethodPost {
		o.other.Add(1)
		o.t.Errorf("request addressed to %s %s, not the official Responses endpoint", r.Method, r.URL)
		return nil, errors.New("refused by test transport")
	}
	clone := r.Clone(r.Context())
	clone.URL.Scheme, clone.URL.Host = o.target.Scheme, o.target.Host
	return o.inner.RoundTrip(clone)
}

func newMockPlanRoute(t *testing.T, handler func(seq int, req capturedPlanRequest, w http.ResponseWriter)) (*mockPlanRoute, *http.Client) {
	t.Helper()
	m := &mockPlanRoute{t: t}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c := capturedPlanRequest{Header: r.Header.Clone(), Raw: string(raw)}
		_ = json.Unmarshal(raw, &c.Body)
		m.mu.Lock()
		m.requests = append(m.requests, c)
		seq := len(m.requests)
		m.mu.Unlock()
		handler(seq, c, w)
	}))
	t.Cleanup(m.srv.Close)
	target, _ := url.Parse(m.srv.URL)
	return m, &http.Client{Transport: officialOnlyTransport{t: t, target: target, inner: http.DefaultTransport, other: new(atomic.Int32)}}
}

func (m *mockPlanRoute) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *mockPlanRoute) request(n int) capturedPlanRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[n]
}

func productionGrant() PrototypeGrant {
	return PrototypeGrant{AccountID: 7, OwnerSubject: "owner", ActorSubject: "owner", Consent: true, Scopes: "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct", Model: "gpt-test-plan"}
}

func productionAdmit(name string) bool { return name == "add_intent" || name == "http_get" }

func productionProvider(t *testing.T, client *http.Client, token PrototypeTokenSource) *ProductionProvider {
	t.Helper()
	if token == nil {
		token = func(context.Context, int64, bool) (string, error) { return "oauth-access-token", nil }
	}
	return productionProviderResend(t, client, token, func(context.Context) error { return nil })
}

// productionProviderResend builds the provider with the given answer to "may
// the request be sent a second time after a 401"; nil is no answer at all.
func productionProviderResend(t *testing.T, client *http.Client, token PrototypeTokenSource, resend func(context.Context) error) *ProductionProvider {
	t.Helper()
	p, err := NewProductionProvider(ProductionConfig{HTTP: client, Grant: productionGrant(), Token: token, ClientID: "oaiapp_test", AdmitTool: productionAdmit, Resend: resend})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var productionTools = []llm.ToolSchema{
	{Name: "http_get", Description: "One GET", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}, "required": []string{"url"}}},
}

const completedEvent = `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":20,"output_tokens":9,"input_tokens_details":{"cached_tokens":4}}}}`

func callEvents(callID, name, namespace, args string, index int) []string {
	return []string{
		fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"function_call","call_id":%q,"name":%q,"namespace":%q,"arguments":""}}`, index, callID, name, namespace),
		fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":%d,"delta":%q}`, index, args[:len(args)/2]),
		fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":%d,"delta":%q}`, index, args[len(args)/2:]),
		fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":%d,"arguments":%q}`, index, args),
		fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"function_call","call_id":%q,"name":%q,"namespace":%q,"arguments":%q}}`, index, callID, name, namespace, args),
	}
}

func apiError(t *testing.T, err error) *APIError {
	t.Helper()
	var e *APIError
	if !errors.As(err, &e) {
		t.Fatalf("want *APIError, got %T %v", err, err)
	}
	return e
}

// The endpoint is a constant of the provider; a configuration cannot name one.
func TestProductionEndpointIsFixed(t *testing.T) {
	p, err := NewProductionProvider(ProductionConfig{Grant: productionGrant(), Token: func(context.Context, int64, bool) (string, error) { return "t", nil }, ClientID: "oaiapp_test", AdmitTool: productionAdmit})
	if err != nil {
		t.Fatal(err)
	}
	if p.Endpoint() != "https://api.openai.com/v1/responses" {
		t.Fatalf("endpoint %q", p.Endpoint())
	}
	if p.http.CheckRedirect == nil {
		t.Fatal("redirects are followed")
	}
}

func TestProductionGrantRequiresOwnerConsentScopesAndAdmission(t *testing.T) {
	token := func(context.Context, int64, bool) (string, error) { return "t", nil }
	base := ProductionConfig{Grant: productionGrant(), Token: token, ClientID: "oaiapp_test", AdmitTool: productionAdmit}
	cases := map[string]func(*ProductionConfig){
		"other actor":      func(c *ProductionConfig) { c.Grant.ActorSubject = "someone-else" },
		"no consent":       func(c *ProductionConfig) { c.Grant.Consent = false },
		"no account":       func(c *ProductionConfig) { c.Grant.AccountID = 0 },
		"no model":         func(c *ProductionConfig) { c.Grant.Model = "" },
		"no token source":  func(c *ProductionConfig) { c.Token = nil },
		"no admission":     func(c *ProductionConfig) { c.AdmitTool = nil },
		"no client id":     func(c *ProductionConfig) { c.ClientID = "" },
		"plan scope":       func(c *ProductionConfig) { c.Grant.Scopes = "openid profile email offline_access resource.invoke" },
		"invoke scope":     func(c *ProductionConfig) { c.Grant.Scopes = "openid chatgpt.tokens.use.direct" },
		"scope substring":  func(c *ProductionConfig) { c.Grant.Scopes = "resource.invoke chatgpt.tokens.use.directory" },
		"identity only":    func(c *ProductionConfig) { c.Grant.Scopes = "openid profile email" },
		"empty scope list": func(c *ProductionConfig) { c.Grant.Scopes = "" },
	}
	for name, mutate := range cases {
		c := base
		mutate(&c)
		if _, err := NewProductionProvider(c); err == nil {
			t.Errorf("%s: provider was built", name)
		}
	}
	c := base
	c.Grant.Scopes = "openid profile email"
	_, err := NewProductionProvider(c)
	if e := apiError(t, err); e.Kind != KindPermission {
		t.Fatalf("missing plan permission reported as %s", e.Kind)
	}
}

// One exchange of two turns: the wire shape of both requests, the namespaced
// call, its result, and the complete history in the second request.
func TestProductionMultiTurnFunctionCallWire(t *testing.T) {
	args := `{"url":"http://192.0.2.10:8080/proof"}`
	mock, client := newMockPlanRoute(t, func(seq int, _ capturedPlanRequest, w http.ResponseWriter) {
		w.Header().Set("X-Request-Id", fmt.Sprintf("req_%d", seq))
		if seq == 1 {
			events := []string{`{"type":"response.created","response":{"status":"in_progress"}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"ENCRYPTED-REASONING-1"}}`}
			events = append(events, callEvents("call_abc", "http_get", ProductionNamespace, args, 1)...)
			sse(w, append(events, completedEvent)...)
			return
		}
		sse(w, `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant"}}`,
			`{"type":"response.output_text.delta","delta":"The body is "}`, `{"type":"response.output_text.delta","delta":"SYNTHETIC."}`, completedEvent)
	})
	p := productionProvider(t, client, nil)
	req := llm.CompletionRequest{System: []string{"You are a careful assistant.", "Use the tool once."}, DynamicBoundary: 1,
		Messages: []llm.Message{llm.UserText("Fetch the page.")}, Tools: productionTools}
	first, stop, usage, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	uses := first.ToolUses()
	if len(uses) != 1 || uses[0].ID != "call_abc" || uses[0].Name != "http_get" || string(uses[0].Input) != args || stop != "end_turn" {
		t.Fatalf("first turn: %+v stop=%q", first, stop)
	}
	if usage.InputTokens != 20 || usage.OutputTokens != 9 || usage.CacheReadTokens != 4 {
		t.Fatalf("usage %+v", usage)
	}
	req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call_abc", "SYNTHETIC \"quoted\"\nline two", false)}})
	second, _, _, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Text() != "The body is SYNTHETIC." || len(second.ToolUses()) != 0 {
		t.Fatalf("second turn: %+v", second)
	}
	if mock.count() != 2 {
		t.Fatalf("%d requests", mock.count())
	}

	one := mock.request(0)
	if got := one.Header.Get("Authorization"); got != "Bearer oauth-access-token" {
		t.Fatalf("authorization %q", got)
	}
	for _, h := range []string{"Openai-Organization", "Openai-Project", "X-Api-Key", "Api-Key", "Chatgpt-Account-Id", "Cookie"} {
		if one.Header.Get(h) != "" {
			t.Errorf("unexpected header %s", h)
		}
	}
	keys := make([]string, 0, len(one.Body))
	for k := range one.Body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "include,input,instructions,model,store,stream,tools" {
		t.Fatalf("top-level request fields: %v", keys)
	}
	if inc, _ := json.Marshal(one.Body["include"]); string(inc) != `["reasoning.encrypted_content"]` {
		t.Fatalf("include: %s", inc)
	}
	if one.Body["store"] != false || one.Body["stream"] != true || one.Body["model"] != "gpt-test-plan" {
		t.Fatalf("store/stream/model: %v %v %v", one.Body["store"], one.Body["stream"], one.Body["model"])
	}
	if one.Body["instructions"] != "You are a careful assistant.\n\nUse the tool once." {
		t.Fatalf("instructions %q", one.Body["instructions"])
	}
	tools := one.Body["tools"].([]any)
	ns := tools[0].(map[string]any)
	if len(tools) != 1 || ns["type"] != "namespace" || ns["name"] != ProductionNamespace {
		t.Fatalf("tools: %v", tools)
	}
	fn := ns["tools"].([]any)[0].(map[string]any)
	if fn["type"] != "function" || fn["name"] != "http_get" || fn["strict"] != false || fn["parameters"] == nil {
		t.Fatalf("function declaration: %v", fn)
	}

	two := mock.request(1)
	input := two.Body["input"].([]any)
	if len(input) != 4 {
		t.Fatalf("second request input: %v", input)
	}
	user, reasoning, call, result := input[0].(map[string]any), input[1].(map[string]any), input[2].(map[string]any), input[3].(map[string]any)
	// The reasoning item that preceded the call is handed back in place,
	// unchanged and without its id (nothing is stored to refer to).
	if summary, _ := json.Marshal(reasoning["summary"]); reasoning["type"] != "reasoning" || reasoning["encrypted_content"] != "ENCRYPTED-REASONING-1" || string(summary) != `[{"text":"plan","type":"summary_text"}]` || len(reasoning) != 3 {
		t.Fatalf("history reasoning item: %v", reasoning)
	}
	if first.Content[0].Type != llm.BlockRedactedThinking || first.Content[1].Type != llm.BlockToolUse {
		t.Fatalf("first turn blocks: %+v", first.Content)
	}
	if user["role"] != "user" || user["content"] != "Fetch the page." {
		t.Fatalf("history user item: %v", user)
	}
	if call["type"] != "function_call" || call["call_id"] != "call_abc" || call["name"] != "http_get" || call["namespace"] != ProductionNamespace || call["arguments"] != args {
		t.Fatalf("history call item: %v", call)
	}
	if result["type"] != "function_call_output" || result["call_id"] != "call_abc" || result["output"] != "SYNTHETIC \"quoted\"\nline two" {
		t.Fatalf("history result item: %v", result)
	}
	for _, item := range input {
		m := item.(map[string]any)
		if m["role"] == "system" || m["id"] != nil {
			t.Fatalf("history item not accepted by the route: %v", m)
		}
	}
	for _, raw := range []string{one.Raw, two.Raw} {
		for _, field := range []string{"previous_response_id", "max_output_tokens", "temperature", "top_p", "metadata", "truncation", "background", "conversation", "max_tool_calls", "safety_identifier", "prompt_cache_retention", `"user":`, "tool_search", "web_search", "code_interpreter", "file_search"} {
			if strings.Contains(raw, field) {
				t.Errorf("request contains %s", field)
			}
		}
	}
}

// The route may name a namespaced call as "namespace.name" without the
// separate field. Both spellings resolve to the declared tool.
func TestProductionAcceptsQualifiedCallName(t *testing.T) {
	_, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
		sse(w, `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"artex.http_get"}}`,
			`{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"url\":\"http://192.0.2.1/\"}"}`, completedEvent)
	})
	msg, _, _, err := productionProvider(t, client, nil).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
	if err != nil || len(msg.ToolUses()) != 1 || msg.ToolUses()[0].Name != "http_get" {
		t.Fatalf("msg=%+v err=%v", msg, err)
	}
}

// A request the route does not accept is refused locally; nothing is sent.
func TestProductionUnsupportedRequestsAreNotSent(t *testing.T) {
	mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { sse(w, completedEvent) })
	p := productionProvider(t, client, nil)
	temp := 0.2
	user := []llm.Message{llm.UserText("go")}
	cases := map[string]llm.CompletionRequest{
		"temperature":       {Messages: user, Temperature: &temp},
		"stop sequences":    {Messages: user, Stop: []string{"x"}},
		"thinking":          {Messages: user, Thinking: "high"},
		"system role":       {Messages: []llm.Message{{Role: "system", Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "x"}}}}},
		"unadmitted tool":   {Messages: user, Tools: []llm.ToolSchema{{Name: "Bash", InputSchema: map[string]any{"type": "object"}}}},
		"fixture name":      {Messages: user, Tools: []llm.ToolSchema{{Name: "fixture_anything", InputSchema: map[string]any{"type": "object"}}}},
		"hosted tool name":  {Messages: user, Tools: []llm.ToolSchema{{Name: "web_search", InputSchema: map[string]any{"type": "object"}}}},
		"tool without spec": {Messages: user, Tools: []llm.ToolSchema{{Name: "http_get"}}},
		"duplicate tool":    {Messages: user, Tools: append(append([]llm.ToolSchema{}, productionTools...), productionTools...)},
		"unanswered call": {Messages: []llm.Message{llm.UserText("go"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "c1", Name: "http_get", Input: json.RawMessage(`{}`)}}}}, Tools: productionTools},
		"orphan result": {Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("nope", "x", false)}}}},
		"history call to unadmitted tool": {Messages: []llm.Message{llm.UserText("go"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "c1", Name: "Bash", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("c1", "x", false)}}}},
		"image in result": {Messages: []llm.Message{llm.UserText("go"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "c1", Name: "http_get", Input: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: "c1", Content: []llm.ContentBlock{{Type: "image"}}}}}}, Tools: productionTools},
	}
	for name, req := range cases {
		_, _, _, err := p.Complete(context.Background(), req)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if e := apiError(t, err); e.Kind != KindUnsupported {
			t.Errorf("%s: %s", name, e.Kind)
		}
	}
	if mock.count() != 0 {
		t.Fatalf("%d requests were sent", mock.count())
	}
}

func jwtFor(claims map[string]any) string {
	enc := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return enc(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." + enc(claims) + ".c2lnbmF0dXJl"
}

// Only an OAuth access token for this client, this resource and the plan
// scopes is put in a request. An API key never is.
func TestProductionCredentialChecksBeforeSending(t *testing.T) {
	now := time.Now()
	good := map[string]any{"aud": Resource, "client_id": "oaiapp_test", "scope": "chatgpt.tokens.use.direct email offline_access openid profile resource.invoke", "exp": now.Add(time.Hour).Unix(), "iss": "https://auth.openai.com"}
	with := func(k string, v any) map[string]any {
		c := map[string]any{}
		for key, val := range good {
			c[key] = val
		}
		c[k] = v
		return c
	}
	refused := map[string]string{
		"api key":           "sk-proj-abcdefghijklmnopqrstuvwxyz",
		"api key legacy":    "sk_live_abcdefgh",
		"other client":      jwtFor(with("client_id", "oaiapp_other")),
		"other resource":    jwtFor(with("aud", "https://chatgpt.com/backend-api")),
		"other resources":   jwtFor(with("aud", []string{"https://example.com", "https://chatgpt.com"})),
		"no plan scope":     jwtFor(with("scope", "openid profile email offline_access resource.invoke")),
		"no invoke scope":   jwtFor(with("scope", "openid chatgpt.tokens.use.direct")),
		"expired":           jwtFor(with("exp", now.Add(-time.Minute).Unix())),
		"empty":             "",
		"api key in bearer": "sk-" + jwtFor(good),
	}
	for name, token := range refused {
		mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { sse(w, completedEvent) })
		p := productionProvider(t, client, func(context.Context, int64, bool) (string, error) { return token, nil })
		_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
		if err == nil || mock.count() != 0 {
			t.Errorf("%s: err=%v requests=%d", name, err, mock.count())
		}
	}
	accepted := map[string]string{
		"jwt":            jwtFor(good),
		"jwt array aud":  jwtFor(with("aud", []string{Resource})),
		"opaque":         "opaque-access-token",
		"jwt few claims": jwtFor(map[string]any{"sub": "x"}),
	}
	for name, token := range accepted {
		mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
			sse(w, `{"type":"response.output_text.delta","delta":"ok"}`, completedEvent)
		})
		p := productionProvider(t, client, func(context.Context, int64, bool) (string, error) { return token, nil })
		if _, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}}); err != nil || mock.count() != 1 {
			t.Errorf("%s: err=%v requests=%d", name, err, mock.count())
		} else if mock.request(0).Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("%s: token not sent as bearer", name)
		}
	}
}

// The token source is asked for the grant's account, and a failure there is
// the end of the request.
func TestProductionTokenSourceIsAccountBoundAndFailsClosed(t *testing.T) {
	mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { sse(w, completedEvent) })
	denied := errors.New("consent revoked")
	var asked []int64
	p := productionProvider(t, client, func(_ context.Context, account int64, _ bool) (string, error) {
		asked = append(asked, account)
		return "", denied
	})
	_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
	if !errors.Is(err, denied) || mock.count() != 0 || len(asked) != 1 || asked[0] != 7 {
		t.Fatalf("err=%v requests=%d asked=%v", err, mock.count(), asked)
	}
}

// A 401 before any stream data forces exactly one refresh. A second 401 ends
// the request; the first token is not sent again.
func TestProductionRefreshOnceAfterUnauthorized(t *testing.T) {
	var forced []bool
	token := func(_ context.Context, _ int64, force bool) (string, error) {
		forced = append(forced, force)
		if force {
			return "refreshed-token", nil
		}
		return "stale-token", nil
	}
	mock, client := newMockPlanRoute(t, func(_ int, req capturedPlanRequest, w http.ResponseWriter) {
		if req.Header.Get("Authorization") != "Bearer refreshed-token" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"detail":"Unauthorized"}`)
			return
		}
		sse(w, `{"type":"response.output_text.delta","delta":"ok"}`, completedEvent)
	})
	asked := 0
	counted := func(context.Context) error { asked++; return nil }
	msg, _, _, err := productionProviderResend(t, client, token, counted).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
	if err != nil || msg.Text() != "ok" || mock.count() != 2 || len(forced) != 2 || forced[0] || !forced[1] || asked != 1 {
		t.Fatalf("msg=%q err=%v requests=%d forced=%v asked=%d", msg.Text(), err, mock.count(), forced, asked)
	}
	// The second request is the caller's to count. If the caller refuses it,
	// or gave the provider no way to ask, it is not sent.
	refusal := errors.New("limit reached")
	for name, resend := range map[string]func(context.Context) error{"refused": func(context.Context) error { return refusal }, "no hook": nil} {
		mock, client = newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { w.WriteHeader(401) })
		_, _, _, err = productionProviderResend(t, client, token, resend).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
		var api *APIError
		if err == nil || mock.count() != 1 || (resend != nil && !errors.Is(err, refusal)) || (resend == nil && (!errors.As(err, &api) || api.Kind != KindAuthentication)) {
			t.Fatalf("%s: err=%v requests=%d; want one request and no second", name, err, mock.count())
		}
	}

	mock, client = newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
		w.Header().Set("X-Request-Id", "req_auth")
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_invalid_user","message":"secret upstream text"}}`)
	})
	_, _, _, err = productionProvider(t, client, token).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
	e := apiError(t, err)
	if e.Kind != KindAuthentication || e.Code != "subscription_sharing_invalid_user" || e.RequestID != "req_auth" || mock.count() != 2 {
		t.Fatalf("%+v requests=%d", e, mock.count())
	}
	if strings.Contains(fmt.Sprintf("%v %+v", err, *e), "secret upstream text") {
		t.Fatal("upstream body text reached the error")
	}
}

// Every documented plan error ends the request after exactly one attempt, with
// its code, parameter, status and request id kept. None is retried and none
// leads anywhere else.
func TestProductionPlanErrorsStopWithoutRetryOrFallback(t *testing.T) {
	type want struct {
		status int
		body   string
		kind   ErrorKind
		code   string
		param  string
	}
	cases := map[string]want{
		"usage limit":       {429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, KindQuota, "subscription_sharing_usage_limit_exceeded", ""},
		"usage unavailable": {503, `{"error":{"code":"subscription_sharing_usage_unavailable"}}`, KindTemporary, "subscription_sharing_usage_unavailable", ""},
		"user unavailable":  {503, `{"error":{"code":"subscription_sharing_user_unavailable"}}`, KindTemporary, "subscription_sharing_user_unavailable", ""},
		"not eligible":      {403, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`, KindPermission, "subscription_sharing_user_not_eligible", ""},
		"unsupported":       {400, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"tools"}}`, KindUnsupported, "subscription_sharing_unsupported_capability", "tools"},
		"route":             {403, `{"error":{"code":"subscription_sharing_route_not_supported"}}`, KindPermission, "subscription_sharing_route_not_supported", ""},
		"scope":             {403, `{"error":{"code":"chatpass_v2_scope_not_authorized"}}`, KindPermission, "chatpass_v2_scope_not_authorized", ""},
		"context":           {403, `{"error":{"code":"chatpass_v2_invalid_authorization_context"}}`, KindPermission, "chatpass_v2_invalid_authorization_context", ""},
		"admission 403":     {403, `{"detail":"region not permitted"}`, KindPermission, "", ""},
		"admission 503":     {503, `{"detail":"direct routing unavailable"}`, KindTemporary, "", ""},
		"plain 429":         {429, `rate limited`, KindRateLimit, "", ""},
		"server error":      {500, `<html>oops</html>`, KindUpstream, "", ""},
		"bad request":       {400, `{"error":{"code":"invalid_request_error","param":"input[0].role"}}`, KindUpstream, "invalid_request_error", "input[0].role"},
	}
	for name, c := range cases {
		mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
			w.Header().Set("X-Request-Id", "req_x")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		})
		_, _, _, err := productionProvider(t, client, nil).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
		e := apiError(t, err)
		if e.Kind != c.kind || e.Code != c.code || e.Param != c.param || e.Status != c.status || e.RequestID != "req_x" || mock.count() != 1 {
			t.Errorf("%s: %+v requests=%d", name, e, mock.count())
		}
	}
}

// Failures after the stream opened: nothing of the response is released, no
// tool call reaches the caller, and the request is not sent again.
func TestProductionStreamFailuresReleaseNothing(t *testing.T) {
	call := callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/"}`, 0)
	type want struct {
		events []string
		cut    bool
		kind   ErrorKind
		shape  string
		code   string
	}
	cases := map[string]want{
		"usage limit mid-stream":  {events: append(append([]string{}, call...), `{"type":"response.failed","response":{"status":"failed","error":{"code":"subscription_sharing_usage_limit_exceeded"}}}`), kind: KindQuota, shape: "stream", code: "subscription_sharing_usage_limit_exceeded"},
		"usage unavailable":       {events: []string{`{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_unavailable"}}}`}, kind: KindTemporary, shape: "stream", code: "subscription_sharing_usage_unavailable"},
		"error event":             {events: append(append([]string{}, call...), `{"type":"error","error":{"code":"server_error"}}`), kind: KindUpstream, shape: "stream", code: "server_error"},
		"incomplete":              {events: append(append([]string{}, call...), `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`), kind: KindIncomplete, shape: "stream"},
		"completed as incomplete": {events: append(append([]string{}, call...), `{"type":"response.completed","response":{"status":"incomplete","usage":{"input_tokens":1,"output_tokens":1}}}`), kind: KindIncomplete, shape: "stream"},
		"connection cut":          {events: call, cut: true, kind: KindIncomplete, shape: "interrupted_stream"},
		"cut inside arguments":    {events: call[:2], cut: true, kind: KindIncomplete, shape: "interrupted_stream"},
		"arguments never closed":  {events: append(append([]string{}, call[:2]...), completedEvent), kind: KindIncomplete, shape: "incomplete_tool_arguments"},
		"empty completion":        {events: []string{completedEvent}, kind: KindIncomplete, shape: "empty_output"},
		"no usage":                {events: append(append([]string{}, call...), `{"type":"response.completed","response":{"status":"completed"}}`), kind: KindIncomplete, shape: "local_output_budget_exceeded"},
		"refusal":                 {events: []string{`{"type":"response.refusal.delta","delta":"no"}`, completedEvent}, kind: KindRefusal, shape: "stream"},
		"undeclared tool":         {events: append(callEvents("c1", "Bash", ProductionNamespace, `{"command":"id"}`, 0), completedEvent), kind: KindUnsupported, shape: "unlisted_function_call"},
		"other namespace":         {events: append(callEvents("c1", "http_get", "someone_else", `{}`, 0), completedEvent), kind: KindUnsupported, shape: "unlisted_function_call"},
		"hosted tool item":        {events: []string{`{"type":"response.output_item.added","output_index":0,"item":{"type":"web_search_call"}}`, completedEvent}, kind: KindUnsupported, shape: "unsupported_output_item"},
		"malformed event":         {events: []string{`{"type":`}, kind: KindUpstream, shape: "invalid_stream_event"},
	}
	for name, c := range cases {
		mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
			w.Header().Set("X-Request-Id", "req_s")
			sse(w, c.events...)
			if c.cut {
				w.(http.Flusher).Flush()
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, _ := hj.Hijack()
					conn.Close()
				}
			}
		})
		events, err := collect(productionProvider(t, client, nil), context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		e := apiError(t, err)
		if e.Kind != c.kind || e.BodyShape != c.shape || e.Code != c.code && c.shape != "unlisted_function_call" || mock.count() != 1 {
			t.Errorf("%s: %+v requests=%d", name, e, mock.count())
		}
		if e.RequestID != "req_s" {
			t.Errorf("%s: request id not kept: %q", name, e.RequestID)
		}
		for _, ev := range events {
			if ev.Type == llm.SEToolUseStart || ev.Type == llm.SEToolInputJSON || ev.Type == llm.SEMessageStop {
				t.Errorf("%s: a tool call or completion was released: %+v", name, ev)
			}
		}
	}
}

func TestProductionTransportFailureAndCancellation(t *testing.T) {
	// A connection that cannot be made is an interrupted exchange, reported
	// without the network error text.
	dead := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp 10.1.2.3:3128: connect: connection refused (proxy secret)")
	})}
	_, _, _, err := productionProvider(t, dead, nil).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
	e := apiError(t, err)
	if e.Kind != KindIncomplete || e.BodyShape != "transport_failure" || strings.Contains(err.Error(), "proxy secret") {
		t.Fatalf("%+v %v", e, err)
	}

	// Cancelling the task's context ends the stream; nothing is released.
	release := make(chan struct{})
	_, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
		sse(w, callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/"}`, 0)...)
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	events, err := collect(productionProvider(t, client, nil), ctx, llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
	if err == nil || len(events) != 0 {
		t.Fatalf("events=%v err=%v", events, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A redirect is not followed: the bearer token goes to the official host only.
func TestProductionDoesNotFollowRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
		w.Header().Set("Location", other.URL+"/v1/responses")
		w.WriteHeader(307)
	})
	_, _, _, err := productionProvider(t, client, nil).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
	if err == nil || mock.count() != 1 || elsewhere.Load() != 0 {
		t.Fatalf("err=%v requests=%d elsewhere=%d", err, mock.count(), elsewhere.Load())
	}
}

// Two calls in one response arrive in order with their own arguments, and a
// later turn carries both calls and both results.
func TestProductionSequentialCallsInOneResponse(t *testing.T) {
	mock, client := newMockPlanRoute(t, func(seq int, _ capturedPlanRequest, w http.ResponseWriter) {
		if seq == 1 {
			events := append(callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/a"}`, 0), callEvents("c2", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/b"}`, 1)...)
			sse(w, append(events, completedEvent)...)
			return
		}
		sse(w, `{"type":"response.output_text.delta","delta":"done"}`, completedEvent)
	})
	p := productionProvider(t, client, nil)
	req := llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools}
	first, _, _, err := p.Complete(context.Background(), req)
	if err != nil || len(first.ToolUses()) != 2 || first.ToolUses()[0].ID != "c1" || first.ToolUses()[1].ID != "c2" || string(first.ToolUses()[1].Input) != `{"url":"http://192.0.2.1/b"}` {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	req.Messages = append(req.Messages, first, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("c1", "A", false), llm.ToolResultText("c2", "B", true)}})
	if _, _, _, err := p.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	input := mock.request(1).Body["input"].([]any)
	var kinds []string
	for _, item := range input {
		m := item.(map[string]any)
		kinds = append(kinds, fmt.Sprintf("%v%v:%v", m["type"], m["role"], m["call_id"]))
	}
	if strings.Join(kinds, " ") != "<nil>user:<nil> function_call<nil>:c1 function_call<nil>:c2 function_call_output<nil>:c1 function_call_output<nil>:c2" {
		t.Fatalf("history order: %v", kinds)
	}
}

// A reasoning item is kept only as the model sent it and only next to the
// call it preceded. One without encrypted content, or one that is not ARTEX's
// own envelope, is not sent.
func TestProductionReasoningItemsAreOpaqueAndBounded(t *testing.T) {
	_, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
		events := []string{
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_0","summary":[]}}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"` + strings.Repeat("A", maxReasoningItemBytes) + `"}}`,
		}
		sse(w, append(append(events, callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/"}`, 2)...), completedEvent)...)
	})
	p := productionProvider(t, client, nil)
	msg, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
	if err != nil || len(msg.Content) != 1 || msg.Content[0].Type != llm.BlockToolUse {
		t.Fatalf("msg=%+v err=%v", msg.Content, err)
	}
	mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { sse(w, completedEvent) })
	p = productionProvider(t, client, nil)
	for name, data := range map[string]string{"anthropic block": "opaque-anthropic-payload", "empty envelope": reasoningEnvelope + `{}`, "broken envelope": reasoningEnvelope + `{`} {
		_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockRedactedThinking, Data: data}, {Type: llm.BlockText, Text: "x"}}}}})
		if err == nil {
			t.Errorf("%s: sent", name)
		}
	}
	if mock.count() != 0 {
		t.Fatalf("%d requests", mock.count())
	}
	// The loopback prototype neither asks for nor forwards reasoning items.
	body, _, err := buildCompatibilityRequest("fixture-model", llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}}, false)
	if err != nil || strings.Contains(string(body), "include") {
		t.Fatalf("prototype request: %s %v", body, err)
	}
}
