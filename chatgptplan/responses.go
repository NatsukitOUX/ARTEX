package chatgptplan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
)

// Model is the account-specific catalog entry intended for display.
type Model struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

type ErrorKind string

const (
	KindAuthentication ErrorKind = "authentication"
	KindPermission     ErrorKind = "permission"
	KindQuota          ErrorKind = "quota_exhausted"
	KindRateLimit      ErrorKind = "rate_limited"
	KindTemporary      ErrorKind = "temporarily_unavailable"
	KindUnsupported    ErrorKind = "unsupported"
	KindRefusal        ErrorKind = "refusal"
	KindIncomplete     ErrorKind = "incomplete"
	KindUpstream       ErrorKind = "upstream_error"
)

// APIError retains safe diagnostics without returning upstream body text or tokens.
type APIError struct {
	Kind       ErrorKind `json:"kind"`
	Status     int       `json:"upstream_status,omitempty"`
	Code       string    `json:"code,omitempty"`
	Param      string    `json:"param,omitempty"`
	RequestID  string    `json:"request_id,omitempty"`
	BodyShape  string    `json:"body_shape,omitempty"`
	MediaType  string    `json:"media_type,omitempty"`
	BodyFormat string    `json:"body_format,omitempty"`
}

func (e *APIError) Error() string {
	switch e.Kind {
	case KindAuthentication:
		return "ChatGPT authorization was rejected; reconnect this account"
	case KindPermission:
		return "ChatGPT plan access is unavailable for this account or workspace"
	case KindQuota:
		return "ChatGPT plan usage limit reached; review ChatGPT Settings → Usage"
	case KindRateLimit:
		return "OpenAI rate limit reached; retry later"
	case KindTemporary:
		return "OpenAI plan usage is temporarily unavailable; retry later"
	case KindUnsupported:
		return "The selected model or request is unsupported for ChatGPT plan usage"
	case KindRefusal:
		return "The model refused the standalone prompt"
	case KindIncomplete:
		return "The model response did not complete"
	default:
		return "OpenAI request failed"
	}
}
func (e *APIError) LocalStatus() int {
	switch e.Kind {
	case KindQuota, KindRateLimit:
		return 429
	case KindTemporary:
		return 503
	default:
		return 502 // upstream 401 must not log the user out of ARTEX
	}
}

var safeCode = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

func safeField(v string) string {
	if safeCode.MatchString(v) {
		return v
	}
	return ""
}

// A parameter path may index an array ("input[0].role", "tools[0].strict").
var safeParam = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]{1,100}$`)

func safeParamField(v string) string {
	if safeParam.MatchString(v) {
		return v
	}
	return ""
}
func requestID(v string) string {
	if len(v) > 128 {
		return ""
	}
	for _, r := range v {
		if r < 33 || r > 126 {
			return ""
		}
	}
	return v
}

func classify(status int, code, param, shape, requestID string) *APIError {
	e := &APIError{Status: status, Code: safeField(code), Param: safeParamField(param), BodyShape: shape, RequestID: requestID}
	switch e.Code {
	case "subscription_sharing_usage_limit_exceeded", "insufficient_quota":
		e.Kind = KindQuota
	case "subscription_sharing_user_not_eligible", "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context", "subscription_sharing_route_not_supported":
		e.Kind = KindPermission
	case "subscription_sharing_invalid_user", "token_expired", "invalid_token":
		e.Kind = KindAuthentication
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		e.Kind = KindTemporary
	case "subscription_sharing_unsupported_capability":
		e.Kind = KindUnsupported
	}
	if e.Kind == "" {
		switch status {
		case 401:
			e.Kind = KindAuthentication
		case 403:
			e.Kind = KindPermission
		case 429:
			e.Kind = KindRateLimit
		case 503:
			e.Kind = KindTemporary
		default:
			e.Kind = KindUpstream
		}
	}
	return e
}
func problemFromBody(status int, raw []byte, id string) *APIError {
	var v struct {
		Error  json.RawMessage `json:"error"`
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return classify(status, "", "", "unknown", id)
	}
	shape := "unknown"
	target := v.Error
	if len(target) > 0 && string(target) != "null" {
		shape = "error"
	} else if len(v.Detail) > 0 && string(v.Detail) != "null" {
		shape = "detail"
		target = v.Detail
	}
	var detail struct {
		Code  string `json:"code"`
		Param string `json:"param"`
	}
	_ = json.Unmarshal(target, &detail)
	return classify(status, detail.Code, detail.Param, shape, id)
}

// ListModels reads the documented ChatGPT plan catalog, retaining its order and
// only entries OpenAI marks for listing. The endpoint is fixed in production.
func (c *Client) ListModels(ctx context.Context, accessToken string) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoints.Models, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	id := requestID(resp.Header.Get("X-Request-Id"))
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, problemFromBody(resp.StatusCode, raw, id)
	}
	var catalog struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			Visibility  string `json:"visibility"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&catalog); err != nil {
		return nil, fmt.Errorf("invalid model catalog: %w", err)
	}
	if catalog.Models == nil {
		return nil, errors.New("model catalog has no models array")
	}
	out := make([]Model, 0, len(catalog.Models))
	seen := map[string]bool{}
	for _, m := range catalog.Models {
		if m.Visibility != "list" || m.Slug == "" || len(m.Slug) > 128 || seen[m.Slug] {
			continue
		}
		seen[m.Slug] = true
		name := m.DisplayName
		if name == "" {
			name = m.Slug
		}
		out = append(out, Model{Slug: m.Slug, DisplayName: name})
	}
	return out, nil
}

const StandalonePrompt = "Say exactly OK."

// InferenceResult contains only visible output and safe request metadata.
type InferenceResult struct {
	Model      string `json:"model"`
	Text       string `json:"text"`
	ExactMatch bool   `json:"exact_match"`
	RequestID  string `json:"request_id,omitempty"`
}

// InferStandalone sends one fixed, harmless request using an OAuth access
// token. It is intentionally not an llm.Provider and cannot invoke tools.
func (c *Client) InferStandalone(ctx context.Context, accessToken, model string) (InferenceResult, error) {
	if model == "" || len(model) > 128 {
		return InferenceResult{}, errors.New("invalid model")
	}
	payload := struct {
		Model string `json:"model"`
		Input []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"input"`
		Store  bool `json:"store"`
		Stream bool `json:"stream"`
	}{Model: model, Store: false, Stream: true}
	payload.Input = []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{{Role: "user", Content: StandalonePrompt}}
	body, err := json.Marshal(payload)
	if err != nil {
		return InferenceResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoints.Responses, bytes.NewReader(body))
	if err != nil {
		return InferenceResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return InferenceResult{}, err
	}
	defer resp.Body.Close()
	id := requestID(resp.Header.Get("X-Request-Id"))
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return InferenceResult{}, problemFromBody(resp.StatusCode, raw, id)
	}
	mediaType := responseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		return consumeResponseStream(io.LimitReader(resp.Body, 2<<20), model, id)
	}
	if mediaType == "missing" {
		// The live public Responses endpoint has returned a valid SSE body
		// without Content-Type. Accept only a framed, typed first event.
		prefix, remainder, ok := readFirstSSEEvent(resp.Body)
		if ok {
			return consumeResponseStream(io.LimitReader(io.MultiReader(bytes.NewReader(prefix), remainder), 2<<20), model, id)
		}
		return InferenceResult{}, &APIError{Kind: KindUpstream, Status: 200, RequestID: id, BodyShape: "unexpected_content_type", MediaType: mediaType, BodyFormat: bodyFormat(prefix)}
	}
	return InferenceResult{}, &APIError{Kind: KindUpstream, Status: 200, RequestID: id, BodyShape: "unexpected_content_type", MediaType: mediaType, BodyFormat: "unread"}
}

// responseMediaType reports only a fixed, safe label. MIME parameters and
// arbitrary upstream header bytes never enter API diagnostics.
func responseMediaType(raw string) string {
	if raw == "" {
		return "missing"
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "invalid"
	}
	switch mediaType {
	case "text/event-stream", "application/json", "text/html", "application/problem+json":
		return mediaType
	default:
		return "other"
	}
}

func bodyFormat(prefix []byte) string {
	trimmed := bytes.TrimSpace(prefix)
	if len(trimmed) == 0 {
		return "empty"
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) {
		return "sse"
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return "json"
	}
	lower := bytes.ToLower(trimmed)
	if bytes.HasPrefix(lower, []byte("<html")) || bytes.HasPrefix(lower, []byte("<!doctype html")) {
		return "html"
	}
	return "other"
}

// readFirstSSEEvent bounds the missing-header sniff to two short lines. It
// replays those bytes to the normal parser; no response body is logged.
func readFirstSSEEvent(body io.Reader) ([]byte, io.Reader, bool) {
	reader := bufio.NewReaderSize(body, 4096)
	first, err := reader.ReadSlice('\n')
	if err != nil {
		return append([]byte(nil), first...), reader, false
	}
	prefix := append([]byte(nil), first...)
	line := strings.TrimSpace(string(first))
	if strings.HasPrefix(line, "event:") {
		eventType := strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		if !responseEventType(eventType) {
			return prefix, reader, false
		}
		second, err := reader.ReadSlice('\n')
		prefix = append(prefix, second...)
		if err != nil {
			return prefix, reader, false
		}
		line = strings.TrimSpace(string(second))
	}
	if !strings.HasPrefix(line, "data:") {
		return prefix, reader, false
	}
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event) != nil || !responseEventType(event.Type) {
		return prefix, reader, false
	}
	return prefix, reader, true
}

func responseEventType(v string) bool { return v == "error" || strings.HasPrefix(v, "response.") }

func consumeResponseStream(body io.Reader, model, id string) (InferenceResult, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var text strings.Builder
	var finalText string
	refused := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
			Text  string `json:"text"`
			Error *struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
			Response *struct {
				Status string `json:"status"`
				Error  *struct {
					Code  string `json:"code"`
					Param string `json:"param"`
				} `json:"error"`
				Output []struct {
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		switch event.Type {
		case "response.output_text.delta":
			if text.Len()+len(event.Delta) > 64<<10 {
				return InferenceResult{}, &APIError{Kind: KindUpstream, RequestID: id, BodyShape: "oversized_output"}
			}
			text.WriteString(event.Delta)
		case "response.output_text.done":
			if event.Text != "" {
				finalText = event.Text
			}
		case "response.refusal.delta", "response.refusal.done":
			refused = true
		case "response.failed", "error":
			code, param := "", ""
			if event.Error != nil {
				code, param = event.Error.Code, event.Error.Param
			}
			if event.Response != nil && event.Response.Error != nil {
				code, param = event.Response.Error.Code, event.Response.Error.Param
			}
			return InferenceResult{}, classify(200, code, param, "stream", id)
		case "response.incomplete":
			return InferenceResult{}, &APIError{Kind: KindIncomplete, Status: 200, RequestID: id, BodyShape: "stream"}
		case "response.completed":
			if event.Response == nil || event.Response.Status != "" && event.Response.Status != "completed" {
				return InferenceResult{}, &APIError{Kind: KindIncomplete, Status: 200, RequestID: id, BodyShape: "stream"}
			}
			for _, item := range event.Response.Output {
				for _, part := range item.Content {
					if part.Type == "refusal" {
						refused = true
					}
					if part.Type == "output_text" && part.Text != "" {
						finalText = part.Text
					}
				}
			}
			if refused {
				return InferenceResult{}, &APIError{Kind: KindRefusal, Status: 200, RequestID: id, BodyShape: "stream"}
			}
			output := text.String()
			if finalText != "" {
				output = finalText
			}
			if output == "" {
				return InferenceResult{}, &APIError{Kind: KindIncomplete, Status: 200, RequestID: id, BodyShape: "empty_output"}
			}
			return InferenceResult{Model: model, Text: output, ExactMatch: output == "OK", RequestID: id}, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return InferenceResult{}, err
	}
	return InferenceResult{}, &APIError{Kind: KindIncomplete, Status: 200, RequestID: id, BodyShape: "interrupted_stream"}
}
