package chatgptplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// The conformance suite replays, through the production provider on a mock
// transport, every response shape recorded from the supervised live pilots
// (testdata/live_response_shapes.json: block types, ARTEX tool names, sizes
// and token counts; no content). What the live route returned is what these
// tests are written against. The event sequence inside each response is still
// the documented one: the live runs before Phase 20C did not record it.

type liveShapeBlock struct {
	Type          string `json:"type"`
	Name          string `json:"name"`
	Bytes         int    `json:"bytes"`
	ArgumentBytes int    `json:"argument_bytes"`
}

type liveShape struct {
	Task         int              `json:"task"`
	Conversation string           `json:"conversation"`
	Blocks       []liveShapeBlock `json:"blocks"`
	InputTokens  int              `json:"input_tokens"`
	OutputTokens int              `json:"output_tokens"`
}

type liveShapes struct {
	Model    string      `json:"model"`
	Accepted []liveShape `json:"accepted"`
	Rejected []struct {
		Task       int    `json:"task"`
		HTTPStatus int    `json:"http_status"`
		Label      string `json:"label"`
	} `json:"rejected"`
}

func loadLiveShapes(t *testing.T) liveShapes {
	t.Helper()
	raw, err := os.ReadFile("testdata/live_response_shapes.json")
	if err != nil {
		t.Fatal(err)
	}
	var s liveShapes
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Accepted) == 0 {
		t.Fatal("no recorded shapes")
	}
	return s
}

// The evidence file itself holds nothing but shapes.
func TestLiveShapeEvidenceHoldsNoContent(t *testing.T) {
	raw, err := os.ReadFile("testdata/live_response_shapes.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	allowedKeys := map[string]bool{"note": true, "model": true, "accepted": true, "rejected": true, "task": true, "conversation": true, "blocks": true,
		"input_tokens": true, "output_tokens": true, "type": true, "name": true, "bytes": true, "argument_bytes": true, "http_status": true, "label": true}
	allowedStrings := map[string]bool{"planner": true, "worker": true, "text": true, "reasoning": true, "tool_use": true, "other": true,
		"add_intent": true, "fixture_http_get": true, "TodoWrite": true, "unexpected_content_type": true}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if !allowedKeys[k] {
					t.Errorf("unexpected key %q", k)
				}
				walk(k, child)
			}
		case []any:
			for _, child := range x {
				walk(key, child)
			}
		case string:
			if key != "note" && key != "model" && !allowedStrings[x] {
				t.Errorf("unexpected string under %q", key)
			}
		}
	}
	walk("", doc)
	for _, secret := range []string{"Bearer ", "eyJ", "sk-", "refresh", "://"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the evidence file contains %q", secret)
		}
	}
}

// eventsFor writes the documented event sequence for a recorded shape, with
// synthetic content of the recorded sizes. It returns the events and the
// content the provider must hand to the agent loop.
func eventsFor(t *testing.T, s liveShape, n int) (events []string, want []llm.ContentBlock) {
	t.Helper()
	events = append(events, `{"type":"response.created","response":{"status":"in_progress"}}`, `{"type":"response.in_progress","response":{"status":"in_progress"}}`)
	overhead := len(reasoningEnvelope) + len(`{"summary":[],"encrypted_content":""}`)
	var pending []string // reasoning envelopes waiting for the next function call
	for i, b := range s.Blocks {
		switch b.Type {
		case "reasoning":
			if b.Bytes < overhead {
				t.Fatalf("shape %d: reasoning block of %d bytes is smaller than its envelope", n, b.Bytes)
			}
			content := strings.Repeat("R", b.Bytes-overhead)
			events = append(events,
				fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"reasoning","id":"rs_%d","summary":[]}}`, i, i),
				fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"reasoning","id":"rs_%d","summary":[],"encrypted_content":%q}}`, i, i, content))
			pending = append(pending, reasoningEnvelope+`{"summary":[],"encrypted_content":"`+content+`"}`)
		case "tool_use":
			// {"k":"xxx"} of exactly the recorded size.
			if b.ArgumentBytes < len(`{"k":""}`) {
				t.Fatalf("shape %d: arguments of %d bytes", n, b.ArgumentBytes)
			}
			args := `{"k":"` + strings.Repeat("a", b.ArgumentBytes-len(`{"k":""}`)) + `"}`
			id := fmt.Sprintf("call_%d_%d", n, i)
			events = append(events, callEvents(id, b.Name, ProductionNamespace, args, i)...)
			for _, r := range pending {
				want = append(want, llm.ContentBlock{Type: llm.BlockRedactedThinking, Data: r})
			}
			pending = nil
			want = append(want, llm.ContentBlock{Type: llm.BlockToolUse, ID: id, Name: b.Name, Input: json.RawMessage(args)})
		case "text":
			text := strings.Repeat("t", b.Bytes)
			half := len(text) / 2
			events = append(events,
				fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"message","role":"assistant"}}`, i),
				fmt.Sprintf(`{"type":"response.content_part.added","output_index":%d,"part":{"type":"output_text"}}`, i),
				fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":%q}`, i, text[:half]),
				fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":%q}`, i, text[half:]),
				fmt.Sprintf(`{"type":"response.output_text.done","output_index":%d}`, i),
				fmt.Sprintf(`{"type":"response.content_part.done","output_index":%d,"part":{"type":"output_text"}}`, i),
				fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"message","role":"assistant"}}`, i))
			want = append(want, llm.ContentBlock{Type: llm.BlockText, Text: text})
		default:
			t.Fatalf("shape %d: block type %q is not one the live route returned", n, b.Type)
		}
	}
	events = append(events, fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":%d,"output_tokens":%d,"input_tokens_details":{"cached_tokens":0}}}}`, s.InputTokens, s.OutputTokens))
	return events, want
}

var conformanceTools = []llm.ToolSchema{
	{Name: "add_intent", Description: "Open one intent", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"k": map[string]any{"type": "string"}}}},
	{Name: "fixture_http_get", Description: "One GET", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"k": map[string]any{"type": "string"}}}},
}

func conformanceProvider(t *testing.T, client *http.Client, shapes *[]ResponseShape, mu *sync.Mutex) *ProductionProvider {
	t.Helper()
	p, err := NewProductionProvider(ProductionConfig{HTTP: client, Grant: productionGrant(), ClientID: "oaiapp_test",
		Token:     func(context.Context, int64, bool) (string, error) { return "oauth-access-token", nil },
		AdmitTool: func(name string) bool { return name == "add_intent" || name == "fixture_http_get" },
		Shape: func(s ResponseShape) {
			mu.Lock()
			*shapes = append(*shapes, s)
			mu.Unlock()
		}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Every response shape the live route returned is accepted, and is handed to
// the agent loop as the same blocks, sizes, stop reason and usage.
func TestConformanceAcceptsEveryRecordedLiveShape(t *testing.T) {
	live := loadLiveShapes(t)
	for n, s := range live.Accepted {
		t.Run(fmt.Sprintf("task%d-%s-%d", s.Task, s.Conversation, n), func(t *testing.T) {
			events, want := eventsFor(t, s, n)
			_, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { sse(w, events...) })
			var shapes []ResponseShape
			var mu sync.Mutex
			p := conformanceProvider(t, client, &shapes, &mu)
			msg, stop, usage, err := p.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: conformanceTools})
			if err != nil {
				t.Fatalf("a shape the live route returned was refused: %v", err)
			}
			if len(msg.Content) != len(want) {
				t.Fatalf("blocks: got %d, want %d (%+v)", len(msg.Content), len(want), blockKinds(msg.Content))
			}
			calls := 0
			for i, b := range msg.Content {
				w := want[i]
				if b.Type != w.Type || b.Name != w.Name || b.ID != w.ID || b.Text != w.Text || b.Data != w.Data || string(b.Input) != string(w.Input) {
					t.Fatalf("block %d: got %s/%s (%d text, %d data, %d input bytes), want %s/%s (%d, %d, %d)", i,
						b.Type, b.Name, len(b.Text), len(b.Data), len(b.Input), w.Type, w.Name, len(w.Text), len(w.Data), len(w.Input))
				}
				if b.Type == llm.BlockToolUse {
					calls++
				}
			}
			// The provider reports end_turn for every completed response; the
			// agent loop goes by the tool calls in the message.
			if stop != "end_turn" || (calls > 0) != (len(msg.ToolUses()) > 0) {
				t.Fatalf("stop reason %q with %d calls", stop, calls)
			}
			if usage.InputTokens != s.InputTokens || usage.OutputTokens != s.OutputTokens {
				t.Fatalf("usage %+v, want %d/%d", usage, s.InputTokens, s.OutputTokens)
			}
			// The recorder saw every event and kept none of the content.
			mu.Lock()
			defer mu.Unlock()
			if len(shapes) != 1 || shapes[0].Outcome != ShapeCompleted || shapes[0].HTTPStatus != 200 || shapes[0].EventCount != len(events) {
				t.Fatalf("recorded shape: %+v, want one completed shape of %d events", shapes, len(events))
			}
			total := 0
			for _, run := range shapes[0].Events {
				total += run.Count
				if !shapeEventType.MatchString(run.Type) || run.Type == "other" {
					t.Errorf("run type %q", run.Type)
				}
			}
			if total != len(events) || shapes[0].Events[len(shapes[0].Events)-1].Type != "response.completed" {
				t.Fatalf("runs: %+v", shapes[0].Events)
			}
			if raw, _ := json.Marshal(shapes[0]); strings.Contains(string(raw), "RRRR") || strings.Contains(string(raw), "tttt") || strings.Contains(string(raw), "aaaa") || strings.Contains(string(raw), fmt.Sprintf("call_%d_", n)) {
				t.Fatalf("the recorded shape holds response content: %s", raw)
			}
		})
	}
}

func blockKinds(blocks []llm.ContentBlock) []string {
	var out []string
	for _, b := range blocks {
		out = append(out, string(b.Type)+":"+b.Name)
	}
	return out
}

// The live route's first stream event can be far larger than a network read:
// it may repeat the request's instructions. Its size must not decide whether
// the response is read as an event stream. (Run 1 was refused as
// unexpected_content_type; only that label was recorded.)
func TestConformanceFirstEventSizeDoesNotDecideAcceptance(t *testing.T) {
	for _, size := range []int{0, 4000, 4096, 4097, 70000, 1 << 20} {
		first := fmt.Sprintf(`{"type":"response.created","response":{"status":"in_progress","instructions":%q}}`, strings.Repeat("i", size))
		_, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
			sse(w, first, `{"type":"response.output_text.delta","delta":"ok"}`, completedEvent)
		})
		var shapes []ResponseShape
		var mu sync.Mutex
		msg, _, _, err := conformanceProvider(t, client, &shapes, &mu).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
		if err != nil || len(msg.Content) != 1 || msg.Content[0].Text != "ok" {
			t.Errorf("first event of %d bytes: %+v %v", size, blockKinds(msg.Content), err)
			continue
		}
		if len(shapes) != 1 || shapes[0].Events[0].Type != "response.created" || shapes[0].Events[0].Bytes < int64(size) {
			t.Errorf("first event of %d bytes: recorded %+v", size, shapes)
		}
		if raw, _ := json.Marshal(shapes); strings.Contains(string(raw), "iiii") {
			t.Errorf("first event of %d bytes: the shape holds its content", size)
		}
	}
}

// Every way the route can fail has one fixed ledger label, and only a 503
// answered at the HTTP level is a temporary condition that may be retried.
// A failed exchange is recorded as a shape too, with a label and no content.
func TestConformanceFailureClassification(t *testing.T) {
	const secret = "sk-should-never-appear and private text"
	cases := []struct {
		name      string
		write     func(w http.ResponseWriter)
		kind      ErrorKind
		retryable bool
		outcome   string
		label     string
	}{
		{"503 plain", func(w http.ResponseWriter) { http.Error(w, `{"error":{"message":"`+secret+`"}}`, 503) }, KindTemporary, true, ShapeFailed, "temporarily_unavailable"},
		{"503 usage unavailable", func(w http.ResponseWriter) {
			w.WriteHeader(503)
			fmt.Fprintf(w, `{"error":{"code":"subscription_sharing_usage_unavailable","message":%q}}`, secret)
		}, KindTemporary, true, ShapeFailed, "temporarily_unavailable"},
		{"503 with a quota code", func(w http.ResponseWriter) {
			w.WriteHeader(503)
			fmt.Fprintf(w, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":%q}}`, secret)
		}, KindQuota, false, ShapeFailed, "quota_exhausted"},
		{"429 usage limit", func(w http.ResponseWriter) {
			w.WriteHeader(429)
			fmt.Fprintf(w, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":%q}}`, secret)
		}, KindQuota, false, ShapeFailed, "quota_exhausted"},
		{"429 rate limit", func(w http.ResponseWriter) { http.Error(w, secret, 429) }, KindRateLimit, false, ShapeFailed, "rate_limited"},
		{"403", func(w http.ResponseWriter) { http.Error(w, secret, 403) }, KindPermission, false, ShapeFailed, "permission"},
		{"500", func(w http.ResponseWriter) { http.Error(w, secret, 500) }, KindUpstream, false, ShapeFailed, "upstream_error"},
		{"502", func(w http.ResponseWriter) { http.Error(w, secret, 502) }, KindUpstream, false, ShapeFailed, "upstream_error"},
		{"200 json, not a stream (run 1)", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"output":%q}`, secret)
		}, KindUpstream, false, ShapeRejected, "unexpected_content_type"},
		{"temporary condition inside a stream", func(w http.ResponseWriter) {
			sse(w, `{"type":"response.created"}`, `{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_unavailable"}}}`)
		}, KindTemporary, false, ShapeFailed, "stream"},
		{"stream cut before completion", func(w http.ResponseWriter) {
			sse(w, `{"type":"response.created"}`, `{"type":"response.output_text.delta","delta":"par"}`)
		}, KindIncomplete, false, ShapeFailed, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) { c.write(w) })
			var shapes []ResponseShape
			var mu sync.Mutex
			_, _, _, err := conformanceProvider(t, client, &shapes, &mu).Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}})
			var api *APIError
			if !errors.As(err, &api) || api.Kind != c.kind {
				t.Fatalf("error %v, want kind %s", err, c.kind)
			}
			if got := FailureLabel(err); got != string(c.kind) {
				t.Errorf("ledger label %q, want %q", got, c.kind)
			}
			if got := RetryableTemporary(err); got != c.retryable {
				t.Errorf("retryable=%v, want %v", got, c.retryable)
			}
			// The provider itself never sends a request twice for these.
			if mock.count() != 1 {
				t.Errorf("%d requests were sent", mock.count())
			}
			if strings.Contains(err.Error(), "sk-should") || strings.Contains(err.Error(), "private text") {
				t.Errorf("the error carries upstream text: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(shapes) != 1 || shapes[0].Outcome != c.outcome || (c.label != "" && shapes[0].Label != c.label) {
				t.Fatalf("recorded shape %+v, want outcome %s label %q", shapes, c.outcome, c.label)
			}
			if raw, _ := json.Marshal(shapes); strings.Contains(string(raw), "sk-should") || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "par") && c.name == "stream cut before completion" && strings.Contains(string(raw), `"par"`) {
				t.Errorf("the recorded shape holds response content: %s", raw)
			}
		})
	}
	if FailureLabel(context.Canceled) != "cancelled" || FailureLabel(context.DeadlineExceeded) != "timeout" || FailureLabel(errors.New("x")) != "unclassified" || FailureLabel(nil) != "" {
		t.Error("labels of non-API errors")
	}
	if RetryableTemporary(errors.New("x")) || RetryableTemporary(nil) || RetryableTemporary(&APIError{Kind: KindTemporary, Status: 200}) {
		t.Error("only an HTTP 503 is retryable")
	}
}

// The shape tap reads lines split at any byte boundary and long lines without
// keeping them.
func TestShapeTapCountsEventsAcrossReadBoundaries(t *testing.T) {
	body := sseBody(`{"type":"response.created"}`, `{"type":"response.output_text.delta","delta":"`+strings.Repeat("x", 200000)+`"}`,
		`{"type":"response.output_text.delta","delta":"y"}`, `{"type":"not a type!"}`, `not json`, `{"type":"response.completed"}`)
	for _, chunk := range []int{1, 7, 4096, len(body)} {
		tap := &shapeTap{src: &chunkReader{data: []byte(body), size: chunk}}
		buf := make([]byte, 8192)
		for {
			if _, err := tap.Read(buf); err != nil {
				break
			}
		}
		s := tap.shape()
		want := []ShapeEvent{{Type: "response.created", Count: 1}, {Type: "response.output_text.delta", Count: 2}, {Type: "other", Count: 2}, {Type: "response.completed", Count: 1}}
		if s.EventCount != 6 || s.TotalBytes != int64(len(body)) || len(s.Events) != len(want) {
			t.Fatalf("chunk %d: %+v", chunk, s)
		}
		for i, w := range want {
			if s.Events[i].Type != w.Type || s.Events[i].Count != w.Count {
				t.Fatalf("chunk %d run %d: %+v, want %+v", chunk, i, s.Events[i], w)
			}
		}
		if cap(tap.partial) > 2*maxShapeLine {
			t.Fatalf("chunk %d: %d bytes of a line were kept", chunk, cap(tap.partial))
		}
		if s.Events[1].Bytes < 200000 {
			t.Fatalf("chunk %d: a long line was counted as %d bytes", chunk, s.Events[1].Bytes)
		}
	}
}

type chunkReader struct {
	data []byte
	size int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, errors.New("EOF")
	}
	n := min(c.size, len(c.data), len(p))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}
