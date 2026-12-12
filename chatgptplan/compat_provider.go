package chatgptplan

// This package-level prototype implements Norma's provider contract against a
// loopback mock only. It is not registered with ARTEX's task provider registry.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/Autumn-27/norma/llm"
)

// PrototypeTokenSource models the server-side, account-bound credential
// resolver. force requests one refresh after a pre-stream 401. Implementations
// must never return an API key or a different account's token.
type PrototypeTokenSource func(ctx context.Context, accountID int64, force bool) (string, error)

type PrototypeGrant struct {
	AccountID    int64
	OwnerSubject string
	ActorSubject string
	Consent      bool
	Scopes       string
	Model        string
}

type CompatibilityConfig struct {
	ResponsesURL string // loopback mock /v1/responses only
	HTTP         *http.Client
	Grant        PrototypeGrant
	Token        PrototypeTokenSource
	// LocalGraphFixture admits only the named ARTEX graph/WebFetch/TodoWrite
	// declarations needed to exercise real agents against a loopback mock.
	// It must never be set by a production task route.
	LocalGraphFixture bool
	// AdmitTool, when set, additionally admits a tool by name. It is the
	// caller's admission table for ARTEX's own tools; a name it does not
	// return true for is refused exactly as before. The name must still be a
	// plain function name, and the provider stays loopback-mock only.
	AdmitTool func(name string) bool
}

type CompatibilityProvider struct {
	endpoint          string
	http              http.Client
	grant             PrototypeGrant
	token             PrototypeTokenSource
	localGraphFixture bool
	admit             func(string) bool
}

var _ llm.Provider = (*CompatibilityProvider)(nil)
var fixtureToolName = regexp.MustCompile(`^fixture_[A-Za-z0-9_]{1,60}$`)
var functionToolName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

const defaultCompatibilityOutputBudget = 32768

// CheckLoopbackMockURL accepts exactly http://127.0.0.1:<port>/v1/responses.
func CheckLoopbackMockURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/v1/responses" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("compatibility provider requires a loopback mock Responses URL")
	}
	if host, _, err := net.SplitHostPort(u.Host); err != nil || host != "127.0.0.1" {
		return errors.New("compatibility provider requires a loopback mock Responses URL")
	}
	return nil
}

func NewCompatibilityProvider(c CompatibilityConfig) (*CompatibilityProvider, error) {
	if err := CheckLoopbackMockURL(c.ResponsesURL); err != nil {
		return nil, err
	}
	g := c.Grant
	if g.AccountID <= 0 || g.OwnerSubject == "" || g.ActorSubject != g.OwnerSubject || !g.Consent || !HasScope(g.Scopes, PlanScope) || !HasScope(g.Scopes, "resource.invoke") || g.Model == "" || len(g.Model) > 128 || c.Token == nil {
		return nil, errors.New("compatibility provider requires account ownership, plan permission and explicit consent")
	}
	client := http.Client{Transport: &http.Transport{Proxy: nil}}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CompatibilityProvider{endpoint: c.ResponsesURL, http: client, grant: g, token: c.Token, localGraphFixture: c.LocalGraphFixture, admit: c.AdmitTool}, nil
}

func compatibleToolName(name string, localGraphFixture bool) bool {
	if fixtureToolName.MatchString(name) {
		return true
	}
	if !localGraphFixture {
		return false
	}
	switch name {
	case "add_intent", "record_fact", "WebFetch", "TodoWrite":
		return true
	default:
		return false
	}
}

type compatItem struct {
	Type      string `json:"type,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   string `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
	// A reasoning item handed back: its summary as received and its
	// encrypted content. Production provider only.
	Summary          json.RawMessage `json:"summary,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
}

// reasoningEnvelope marks a Norma redacted-thinking block that carries one
// Responses reasoning item. The item is opaque to ARTEX: it is stored with
// the assistant message it belongs to and handed back unchanged, in place.
const reasoningEnvelope = "artex-plan-reasoning:"

const maxReasoningItemBytes = 512 << 10

type reasoningItem struct {
	Summary          json.RawMessage `json:"summary"`
	EncryptedContent string          `json:"encrypted_content"`
}

func decodeReasoningBlock(data string) (reasoningItem, bool) {
	var item reasoningItem
	if !strings.HasPrefix(data, reasoningEnvelope) || json.Unmarshal([]byte(strings.TrimPrefix(data, reasoningEnvelope)), &item) != nil || item.EncryptedContent == "" {
		return item, false
	}
	if len(item.Summary) == 0 || !json.Valid(item.Summary) {
		item.Summary = json.RawMessage(`[]`)
	}
	return item, true
}

type compatFunction struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
	// Strict is sent only by the production provider, and only as false:
	// ARTEX's tool schemas are not written for strict mode.
	Strict *bool `json:"strict,omitempty"`
}

// wireOptions are the differences between the loopback prototype and the
// production provider in what is put on the wire. Everything else, request
// building and stream parsing alike, is one code path.
type wireOptions struct {
	namespace   string
	description string
	// fixture admits the fixture_* names and, with localGraphFixture, the small
	// graph set. The production provider admits by its table only.
	fixture           bool
	localGraphFixture bool
	admit             func(string) bool
	explicitNonStrict bool
	// reasoning asks for encrypted reasoning items and hands them back with
	// the conversation. With store false this is the only way a reasoning
	// model keeps its working across a tool call.
	reasoning bool
}

func (o wireOptions) admits(name string) bool {
	if o.fixture && compatibleToolName(name, o.localGraphFixture) {
		return true
	}
	return o.admit != nil && functionToolName.MatchString(name) && o.admit(name)
}

const compatNamespaceName = "artex_fixture"

type compatNamespace struct {
	Type        string           `json:"type"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Tools       []compatFunction `json:"tools"`
}

type compatRequest struct {
	Model        string            `json:"model"`
	Instructions string            `json:"instructions,omitempty"`
	Input        []compatItem      `json:"input"`
	Tools        []compatNamespace `json:"tools,omitempty"`
	Include      []string          `json:"include,omitempty"`
	Store        bool              `json:"store"`
	Stream       bool              `json:"stream"`
}

func buildCompatibilityRequest(model string, req llm.CompletionRequest, localGraphFixture bool) ([]byte, map[string]bool, error) {
	return buildCompatibilityRequestAdmit(model, req, localGraphFixture, nil)
}

func buildCompatibilityRequestAdmit(model string, req llm.CompletionRequest, localGraphFixture bool, admit func(string) bool) ([]byte, map[string]bool, error) {
	return buildResponsesRequest(model, req, wireOptions{namespace: compatNamespaceName, description: "Local synthetic fixture functions", fixture: true, localGraphFixture: localGraphFixture, admit: admit})
}

// buildResponsesRequest turns one Norma request into a plan-route Responses
// request: the whole conversation as the input array, store false, stream
// true, function tools in one namespace, and nothing the preview does not
// accept. A request that cannot be expressed that way is refused, not trimmed.
func buildResponsesRequest(model string, req llm.CompletionRequest, o wireOptions) ([]byte, map[string]bool, error) {
	compatibleToolName := func(name string, _ bool) bool { return o.admits(name) }
	localGraphFixture := o.localGraphFixture
	// DynamicBoundary is Norma's local prompt-cache hint, not a Responses
	// request field. Preserve every system segment in instructions; the plan
	// route does not promise the same cache segmentation.
	if req.DynamicBoundary < 0 || req.DynamicBoundary > len(req.System) || req.MaxTokens < 0 || req.Temperature != nil || len(req.Stop) != 0 || req.Thinking != "" {
		return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_request_option"}
	}
	body := compatRequest{Model: model, Instructions: strings.Join(req.System, "\n\n"), Input: []compatItem{}, Store: false, Stream: true}
	if o.reasoning {
		body.Include = []string{"reasoning.encrypted_content"}
	}
	pendingResults := map[string]bool{}
	seenCallIDs := map[string]bool{}
	for _, m := range req.Messages {
		if m.Role != llm.RoleUser && m.Role != llm.RoleAssistant {
			return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_role"}
		}
		var text strings.Builder
		flush := func() {
			if text.Len() > 0 {
				body.Input = append(body.Input, compatItem{Role: string(m.Role), Content: text.String()})
				text.Reset()
			}
		}
		for _, block := range m.Content {
			switch block.Type {
			case llm.BlockText:
				text.WriteString(block.Text)
			case llm.BlockRedactedThinking:
				item, ok := decodeReasoningBlock(block.Data)
				if !o.reasoning || m.Role != llm.RoleAssistant || !ok {
					return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_history_item"}
				}
				flush()
				body.Input = append(body.Input, compatItem{Type: "reasoning", Summary: item.Summary, EncryptedContent: item.EncryptedContent})
			case llm.BlockToolUse:
				flush()
				if m.Role != llm.RoleAssistant || block.ID == "" || seenCallIDs[block.ID] || !compatibleToolName(block.Name, localGraphFixture) || !json.Valid(block.Input) {
					return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_history_item"}
				}
				pendingResults[block.ID] = true
				seenCallIDs[block.ID] = true
				body.Input = append(body.Input, compatItem{Type: "function_call", CallID: block.ID, Name: block.Name, Namespace: o.namespace, Arguments: string(block.Input)})
			case llm.BlockToolResult:
				flush()
				if m.Role != llm.RoleUser || !pendingResults[block.ToolUseID] {
					return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_history_item"}
				}
				delete(pendingResults, block.ToolUseID)
				var result strings.Builder
				for _, part := range block.Content {
					if part.Type != llm.BlockText {
						return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_history_item"}
					}
					result.WriteString(part.Text)
				}
				body.Input = append(body.Input, compatItem{Type: "function_call_output", CallID: block.ToolUseID, Output: result.String()})
			default:
				return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_history_item"}
			}
		}
		flush()
	}
	if len(pendingResults) != 0 {
		return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unanswered_history_call"}
	}
	allowed := make(map[string]bool, len(req.Tools))
	if len(req.Tools) > 0 {
		ns := compatNamespace{Type: "namespace", Name: o.namespace, Description: o.description}
		var strict *bool
		if o.explicitNonStrict {
			strict = new(bool)
		}
		for _, tool := range req.Tools {
			if !compatibleToolName(tool.Name, localGraphFixture) || allowed[tool.Name] || tool.InputSchema == nil {
				// Param names the refused declaration for the operator's log;
				// it is a local tool name, never model or target content.
				return nil, nil, &APIError{Kind: KindUnsupported, BodyShape: "unsupported_tool", Param: tool.Name}
			}
			allowed[tool.Name] = true
			ns.Tools = append(ns.Tools, compatFunction{Type: "function", Name: tool.Name, Description: tool.Description, Parameters: tool.InputSchema, Strict: strict})
		}
		body.Tools = []compatNamespace{ns}
	}
	encoded, err := json.Marshal(body)
	return encoded, allowed, err
}

// Complete satisfies Norma's non-streaming interface while still using the
// plan route's mandatory streaming HTTP transport. No JSON/non-stream request
// is ever sent.
func (p *CompatibilityProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for event, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", acc.Usage, err
		}
		acc.Add(event)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

func (p *CompatibilityProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return streamResponses(ctx, req, &responsesWire{endpoint: p.endpoint, http: &p.http, grant: p.grant, token: p.token,
		opts: wireOptions{namespace: compatNamespaceName, description: "Local synthetic fixture functions", fixture: true, localGraphFixture: p.localGraphFixture, admit: p.admit}})
}

// responsesWire is one provider's fixed transport: where it sends, as whom,
// and with which admission. Both providers stream through it.
type responsesWire struct {
	endpoint string
	http     *http.Client
	grant    PrototypeGrant
	token    PrototypeTokenSource
	opts     wireOptions
	// checkToken, when set, is applied to every access token before it is put
	// in a request. An error means the request is not sent.
	checkToken func(token string) error
	// observe, when set, is told about each HTTP exchange: "sent" before the
	// request leaves, then "response" with the status and request id, or
	// "no_response". It receives nothing of the request or response bodies.
	observe func(event string, status int, requestID string)
	// reject, when set, is told about a 200 response that was not read as an
	// event stream. The error carries fixed labels only.
	reject func(rejected *APIError)
	// shape, when set, is told what each response looked like: status, how
	// it ended and the runs of stream event types with their sizes. It
	// receives no header, no body text and no identifier.
	shape func(ResponseShape)
	// resend is asked before the request is sent a second time after a 401
	// and a token refresh. The second request is a model request of its own:
	// the caller counts it against its limits here, or refuses it.
	resend func(context.Context) error
	// countedResend: without a resend hook the request is not sent again.
	countedResend bool
}

func (p *responsesWire) noteShape(s ResponseShape) {
	if p.shape != nil {
		p.shape(s)
	}
}

func (p *responsesWire) note(event string, status int, requestID string) {
	if p.observe != nil {
		p.observe(event, status, requestID)
	}
}

func streamResponses(ctx context.Context, req llm.CompletionRequest, p *responsesWire) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		body, allowed, err := buildResponsesRequest(p.grant.Model, req, p.opts)
		if err != nil {
			var refused *APIError
			if errors.As(err, &refused) && refused.BodyShape != "" {
				slog.Warn("[plan] request not sent: "+refused.BodyShape, "tool", refused.Param)
			}
			yield(llm.StreamEvent{}, err)
			return
		}
		for attempt := 0; attempt < 2; attempt++ {
			token, err := p.token(ctx, p.grant.AccountID, attempt == 1)
			if err != nil || token == "" {
				if err == nil {
					err = &APIError{Kind: KindAuthentication}
				}
				yield(llm.StreamEvent{}, err)
				return
			}
			if p.checkToken != nil {
				if err := p.checkToken(token); err != nil {
					yield(llm.StreamEvent{}, err)
					return
				}
			}
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
			if err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
			httpReq.Header.Set("Authorization", "Bearer "+token)
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set("Accept", "text/event-stream")
			p.note("sent", 0, "")
			resp, err := p.http.Do(httpReq)
			if err != nil {
				p.note("no_response", 0, "")
				p.noteShape(ResponseShape{Outcome: ShapeFailed, Label: "no_response"})
				yield(llm.StreamEvent{}, transportError(ctx, err))
				return
			}
			id := requestID(resp.Header.Get("X-Request-Id"))
			p.note("response", resp.StatusCode, id)
			if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
				resp.Body.Close()
				p.noteShape(ResponseShape{HTTPStatus: resp.StatusCode, Outcome: ShapeFailed, Label: LabelUnauthorizedBeforeRefresh})
				if p.resend == nil && p.countedResend {
					yield(llm.StreamEvent{}, &APIError{Kind: KindAuthentication, Status: resp.StatusCode, RequestID: id})
					return
				}
				if p.resend != nil {
					if err := p.resend(ctx); err != nil {
						yield(llm.StreamEvent{}, err)
						return
					}
				}
				continue
			}
			if resp.StatusCode != http.StatusOK {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				problem := problemFromBody(resp.StatusCode, raw, id)
				p.noteShape(ResponseShape{HTTPStatus: resp.StatusCode, Outcome: ShapeFailed, Label: string(problem.Kind), TotalBytes: int64(len(raw))})
				yield(llm.StreamEvent{}, problem)
				return
			}
			reader, rejected := openResponseStream(resp, id)
			if rejected != nil {
				resp.Body.Close()
				if p.reject != nil {
					p.reject(rejected)
				}
				p.noteShape(ResponseShape{HTTPStatus: resp.StatusCode, Outcome: ShapeRejected, Label: rejected.BodyShape})
				yield(llm.StreamEvent{}, rejected)
				return
			}
			var tap *shapeTap
			if p.shape != nil {
				tap = &shapeTap{src: reader}
				reader = tap
			}
			localBudget := req.MaxTokens
			if localBudget == 0 {
				localBudget = defaultCompatibilityOutputBudget
			}
			err = consumeResponsesStream(ctx, io.LimitReader(reader, 8<<20), allowed, localBudget, p.opts.namespace, p.opts.reasoning, yield)
			resp.Body.Close()
			if tap != nil {
				s := tap.shape()
				s.HTTPStatus, s.Outcome = resp.StatusCode, ShapeCompleted
				var apiErr *APIError
				if errors.As(err, &apiErr) {
					s.Outcome, s.Label = ShapeFailed, apiErr.BodyShape
					if s.Label == "" {
						s.Label = string(apiErr.Kind)
					}
				} else if err != nil {
					s.Outcome, s.Label = ShapeFailed, "interrupted"
				}
				p.noteShape(s)
			}
			if err != nil {
				var apiErr *APIError
				if errors.As(err, &apiErr) && apiErr.RequestID == "" {
					apiErr.RequestID = id
				} else if !errors.As(err, &apiErr) {
					err = transportError(ctx, err)
				}
				yield(llm.StreamEvent{}, err)
			}
			return
		}
	}
}

// transportError keeps cancellation as it is and reports any other transport
// failure as an interrupted exchange, without the error text of the network
// stack (which can name a proxy or an address).
func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &APIError{Kind: KindIncomplete, BodyShape: "transport_failure"}
}

func consumeCompatibilityStream(ctx context.Context, body io.Reader, allowed map[string]bool, maxOutputTokens int, yield func(llm.StreamEvent, error) bool) error {
	return consumeResponsesStream(ctx, body, allowed, maxOutputTokens, compatNamespaceName, false, yield)
}

func consumeResponsesStream(ctx context.Context, body io.Reader, allowed map[string]bool, maxOutputTokens int, namespace string, keepReasoning bool, yield func(llm.StreamEvent, error) bool) error {
	scan := bufio.NewScanner(body)
	scan.Buffer(make([]byte, 4096), 2<<20)
	var data strings.Builder
	completed, refused, outputSeen := false, false, false
	// Observed UTF-8 bytes are a deliberately conservative local ceiling for
	// visible output. They stop a runaway stream before tools can execute; the
	// terminal usage check also catches unobserved reasoning tokens.
	outputBytes := 0
	addOutput := func(s string) error {
		outputBytes += len(s)
		if maxOutputTokens > 0 && outputBytes > maxOutputTokens {
			return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "local_output_budget_exceeded"}
		}
		return nil
	}
	type streamedCall struct {
		id, name string
		index    int
		args     strings.Builder
		parts    []string
		done     bool
		// reasoning holds the reasoning items that came before this call in
		// the response, in order. They are released with it and only with it.
		reasoning []string
	}
	var calls []*streamedCall
	var reasoningBefore []string
	active := -1
	process := func() error {
		if data.Len() == 0 {
			return nil
		}
		defer data.Reset()
		var e struct {
			Type        string `json:"type"`
			Delta       string `json:"delta"`
			Arguments   string `json:"arguments"`
			OutputIndex int    `json:"output_index"`
			Item        struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
				Arguments string `json:"arguments"`
				// reasoning items only
				Summary          json.RawMessage `json:"summary"`
				EncryptedContent string          `json:"encrypted_content"`
			} `json:"item"`
			Response struct {
				Status string `json:"status"`
				Output []struct {
					Content []struct {
						Type string `json:"type"`
					} `json:"content"`
				} `json:"output"`
				Error *struct {
					Code  string `json:"code"`
					Param string `json:"param"`
				} `json:"error"`
				Usage *struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
					InputDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
			Error *struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data.String()), &e) != nil {
			return &APIError{Kind: KindUpstream, BodyShape: "invalid_stream_event"}
		}
		switch e.Type {
		case "response.output_text.delta":
			if err := addOutput(e.Delta); err != nil {
				return err
			}
			if e.Delta != "" {
				outputSeen = true
			}
			if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: e.Delta}, nil) {
				return io.EOF
			}
		case "response.output_item.added":
			if e.Item.Type == "function_call" {
				if active >= 0 && !calls[active].done {
					return &APIError{Kind: KindUnsupported, BodyShape: "interleaved_tool_calls"}
				}
				name := strings.TrimPrefix(e.Item.Name, namespace+".")
				if !allowed[name] || e.Item.CallID == "" || (e.Item.Namespace != "" && e.Item.Namespace != namespace) || e.OutputIndex < 0 {
					// Code and Param carry the refused namespace and name when
					// they are plain identifiers, for the operator's diagnosis.
					return &APIError{Kind: KindUnsupported, BodyShape: "unlisted_function_call", Code: safeField(e.Item.Namespace), Param: safeField(e.Item.Name)}
				}
				for _, call := range calls {
					if call.id == e.Item.CallID || call.index == e.OutputIndex {
						return &APIError{Kind: KindUpstream, BodyShape: "duplicate_call_id"}
					}
				}
				calls = append(calls, &streamedCall{id: e.Item.CallID, name: name, index: e.OutputIndex, reasoning: reasoningBefore})
				reasoningBefore = nil
				active = len(calls) - 1
				outputSeen = true
				if e.Item.Arguments != "" {
					if err := addOutput(e.Item.Arguments); err != nil {
						return err
					}
					calls[active].args.WriteString(e.Item.Arguments)
					calls[active].parts = append(calls[active].parts, e.Item.Arguments)
				}
			} else if e.Item.Type != "message" && e.Item.Type != "reasoning" {
				// A reasoning item is the model's own working and asks for
				// nothing; it is not kept and not sent back (store is false, so
				// the next request could not refer to it). Any other item type
				// is a hosted tool or a capability this route was not offered.
				return &APIError{Kind: KindUnsupported, BodyShape: "unsupported_output_item"}
			}
		case "response.function_call_arguments.delta":
			if active < 0 || calls[active].done || e.OutputIndex != calls[active].index {
				return &APIError{Kind: KindUpstream, BodyShape: "orphan_tool_arguments"}
			}
			if err := addOutput(e.Delta); err != nil {
				return err
			}
			calls[active].args.WriteString(e.Delta)
			calls[active].parts = append(calls[active].parts, e.Delta)
		case "response.function_call_arguments.done", "response.output_item.done":
			if keepReasoning && e.Type == "response.output_item.done" && e.Item.Type == "reasoning" && e.Item.EncryptedContent != "" {
				raw, err := json.Marshal(reasoningItem{Summary: e.Item.Summary, EncryptedContent: e.Item.EncryptedContent})
				if err == nil && len(raw) <= maxReasoningItemBytes {
					reasoningBefore = append(reasoningBefore, reasoningEnvelope+string(raw))
				}
				return nil
			}
			if active >= 0 && e.OutputIndex == calls[active].index && (e.Type == "response.function_call_arguments.done" || e.Item.Type == "function_call") {
				call := calls[active]
				final := e.Arguments
				if e.Type == "response.output_item.done" {
					final = e.Item.Arguments
				}
				if final != "" && call.args.Len() == 0 {
					if err := addOutput(final); err != nil {
						return err
					}
					call.args.WriteString(final)
					call.parts = append(call.parts, final)
				} else if final != "" && final != call.args.String() {
					return &APIError{Kind: KindUpstream, BodyShape: "tool_arguments_mismatch"}
				}
				if !json.Valid([]byte(call.args.String())) {
					return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "incomplete_tool_arguments"}
				}
				call.done = true
			}
		case "response.refusal.delta", "response.refusal.done":
			refused = true
		case "response.failed", "error":
			code, param := "", ""
			if e.Response.Error != nil {
				code, param = e.Response.Error.Code, e.Response.Error.Param
			}
			if e.Error != nil {
				code, param = e.Error.Code, e.Error.Param
			}
			return classify(200, code, param, "stream", "")
		case "response.incomplete":
			return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "stream"}
		case "response.completed":
			for _, item := range e.Response.Output {
				for _, part := range item.Content {
					if part.Type == "refusal" {
						refused = true
					}
				}
			}
			for _, call := range calls {
				if !call.done || !json.Valid([]byte(call.args.String())) {
					return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "incomplete_tool_arguments"}
				}
			}
			if refused {
				return &APIError{Kind: KindRefusal, Status: 200, BodyShape: "stream"}
			}
			if !outputSeen {
				return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "empty_output"}
			}
			if e.Response.Status != "" && e.Response.Status != "completed" {
				return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "stream"}
			}
			if e.Response.Usage == nil || e.Response.Usage.OutputTokens < 0 || e.Response.Usage.OutputTokens > maxOutputTokens {
				return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "local_output_budget_exceeded"}
			}
			// Norma dispatches a streamed tool when the next event arrives.
			// Hold calls until the terminal success frame has been validated.
			for _, call := range calls {
				if err := ctx.Err(); err != nil {
					return err
				}
				for _, r := range call.reasoning {
					if !yield(llm.StreamEvent{Type: llm.SERedactedThinking, Text: r}, nil) {
						return io.EOF
					}
				}
				if !yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: call.id, ToolName: call.name}, nil) {
					return io.EOF
				}
				for _, part := range call.parts {
					if err := ctx.Err(); err != nil {
						return err
					}
					if !yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: part}, nil) {
						return io.EOF
					}
				}
			}
			completed = true
			u := llm.Usage{}
			if e.Response.Usage != nil {
				u.InputTokens, u.OutputTokens, u.CacheReadTokens = e.Response.Usage.InputTokens, e.Response.Usage.OutputTokens, e.Response.Usage.InputDetails.CachedTokens
			}
			if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn", Usage: u}, nil) {
				return io.EOF
			}
			if !yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil) {
				return io.EOF
			}
		}
		return nil
	}
	for scan.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scan.Text()
		if line == "" {
			if err := process(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if completed {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scan.Err(); err != nil {
		if ctx.Err() != nil {
			return err
		}
		// The connection ended inside the stream. Nothing was released.
		return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "interrupted_stream"}
	}
	if completed {
		return nil
	}
	return &APIError{Kind: KindIncomplete, Status: 200, BodyShape: "interrupted_stream"}
}
