package chatgptplan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// Diagnostics of a 200 response that is not read as an event stream. Added
// after the first supervised live request stopped with
// "unexpected_content_type" and nothing in the record said which content type
// or body had arrived.

const (
	diagBodySecret   = "SECRET-BODY-MARKER-7f3a"
	diagHeaderSecret = "SECRET-HEADER-MARKER-91c2"
	diagToken        = "oauth-access-token"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLog sends the process log to a buffer for the test.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buf
}

// writeBody answers 200 with the given Content-Type; "" sends no such header.
func writeBody(w http.ResponseWriter, contentType, body string) {
	if contentType == "" {
		w.Header()["Content-Type"] = nil
	} else {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("X-Request-Id", "req_diag")
	w.Header().Set("Set-Cookie", "session="+diagHeaderSecret)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func sseBody(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	return b.String()
}

func TestProductionRejectedResponseDiagnostics(t *testing.T) {
	call := callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/"}`, 0)
	validStream := sseBody(append(append([]string{}, call...), completedEvent)...)
	jsonBody := `{"id":"resp_1","output":[{"type":"message","content":"` + diagBodySecret + `"}]}`
	htmlBody := "<!DOCTYPE html><html><body>" + diagBodySecret + "</body></html>"
	big := strings.Repeat("A", 3<<20)
	cases := []struct {
		name, contentType, body            string
		header, media, format, streamStart string
	}{
		{"json", "application/json", jsonBody, "present", "application/json", "json", ""},
		{"json with charset", "application/json; charset=utf-8", jsonBody, "present", "application/json", "json", ""},
		{"problem json", "application/problem+json", jsonBody, "present", "application/problem+json", "json", ""},
		{"html", "text/html; charset=utf-8", htmlBody, "present", "text/html", "html", ""},
		{"json header on a valid stream", "application/json", validStream, "present", "application/json", "sse", ""},
		{"plain text header on a valid stream", "text/plain", validStream, "present", "text/plain", "sse", ""},
		{"unsupported type", "application/x-ndjson", jsonBody, "present", "other", "json", ""},
		{"octet stream, empty", "application/octet-stream", "", "present", "other", "empty", ""},
		{"malformed header", "text/event-stream; secret=" + diagHeaderSecret + "; bad", validStream, "present", "invalid", "sse", ""},
		{"header that is only a word", diagHeaderSecret, validStream, "present", "other", "sse", ""},
		{"large sensitive json", "application/json", `{"pad":"` + big + `","secret":"` + diagBodySecret + `"}`, "present", "application/json", "json", ""},
		{"large sensitive text", "text/plain", diagBodySecret + big, "present", "text/plain", "other", ""},
		{"no header, json", "", jsonBody + "\n", "absent", "missing", "json", "no_data_line"},
		{"no header, json without newline", "", jsonBody, "absent", "missing", "json", "line_not_terminated"},
		{"no header, html", "", htmlBody + "\n", "absent", "missing", "html", "no_data_line"},
		{"no header, text", "", "upstream said " + diagBodySecret + "\n", "absent", "missing", "other", "no_data_line"},
		{"no header, empty", "", "", "absent", "missing", "empty", "empty_body"},
		{"no header, foreign event", "", "data: {\"type\":\"unrelated\",\"x\":\"" + diagBodySecret + "\"}\n\n", "absent", "missing", "sse", "data_not_a_response_event"},
		{"no header, foreign event name", "", "event: ping\ndata: {}\n\n", "absent", "missing", "sse", "event_not_a_response_event"},
		{"no header, data is not json", "", "data: " + diagBodySecret + "\n\n", "absent", "missing", "sse", "data_not_json"},
		{"no header, endless first line", "", "data: {\"type\":\"response.created\",\"pad\":\"" + big + diagBodySecret, "absent", "missing", "sse", "line_too_long"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLog(t)
			mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
				writeBody(w, c.contentType, c.body)
			})
			events, err := collect(productionProvider(t, client, nil), context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
			if err == nil {
				t.Fatal("a response that is not an event stream was accepted")
			}
			e := apiError(t, err)
			if e.Kind != KindUpstream || e.Status != 200 || e.BodyShape != "unexpected_content_type" || e.RequestID != "req_diag" {
				t.Errorf("classification: %+v", e)
			}
			if e.ContentTypeHeader != c.header || e.MediaType != c.media || e.BodyFormat != c.format || e.StreamStart != c.streamStart {
				t.Errorf("labels: header=%q media=%q format=%q start=%q, want %q %q %q %q", e.ContentTypeHeader, e.MediaType, e.BodyFormat, e.StreamStart, c.header, c.media, c.format, c.streamStart)
			}
			if mock.count() != 1 {
				t.Errorf("requests=%d, want exactly one (no retry)", mock.count())
			}
			if len(events) != 0 {
				t.Errorf("events were released from a rejected response: %+v", events)
			}
			encoded, _ := json.Marshal(e)
			log := logs.String()
			for _, where := range []string{err.Error(), fmt.Sprintf("%+v", e), string(encoded), log} {
				for _, secret := range []string{diagBodySecret, diagHeaderSecret, diagToken, "AAAAAAAA", "<html", "resp_1"} {
					if strings.Contains(where, secret) {
						t.Errorf("%q leaked into diagnostics: %.300s", secret, where)
					}
				}
			}
			if len(log) > 4096 {
				t.Errorf("log grew to %d bytes for one rejected response", len(log))
			}
			line := ""
			for _, l := range strings.Split(log, "\n") {
				if strings.Contains(l, "model response rejected") {
					line = l
				}
			}
			for _, want := range []string{"[plan-live]", "unexpected_content_type", "status=200", "request_id=req_diag", "content_type_header=" + c.header, "media_type=" + c.media, "body_format=" + c.format} {
				if !strings.Contains(line, want) {
					t.Errorf("log line lacks %q: %s", want, line)
				}
			}
			if c.streamStart != "" && !strings.Contains(line, "stream_start="+c.streamStart) {
				t.Errorf("log line lacks the stream start label: %s", line)
			}
		})
	}
}

func TestProductionAcceptsOnlyEventStreams(t *testing.T) {
	call := callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/"}`, 0)
	stream := sseBody(append(append([]string{}, call...), completedEvent)...)
	// The first event of a real response repeats the request's instructions
	// and tools: far longer than one network buffer.
	created := `{"type":"response.created","response":{"status":"in_progress","instructions":"` + strings.Repeat("planner prompt ", 40000) + `"}}`
	cases := []struct{ name, contentType, body string }{
		{"event stream", "text/event-stream", stream},
		{"event stream with charset", "text/event-stream; charset=utf-8", stream},
		{"event stream, upper case", "TEXT/EVENT-STREAM", stream},
		{"no header, valid stream", "", stream},
		{"no header, named event", "", "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" + stream},
		{"no header, long first event", "", sseBody(created) + stream},
		{"no header, long named first event", "", "event: response.created\ndata: " + created + "\n\n" + stream},
		{"event stream, long first event", "text/event-stream", sseBody(created) + stream},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLog(t)
			mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
				writeBody(w, c.contentType, c.body)
			})
			events, err := collect(productionProvider(t, client, nil), context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
			if err != nil {
				t.Fatalf("valid event stream refused: %+v", err)
			}
			started, stopped := 0, 0
			for _, ev := range events {
				switch ev.Type {
				case llm.SEToolUseStart:
					started++
				case llm.SEMessageStop:
					stopped++
				}
			}
			if started != 1 || stopped != 1 || mock.count() != 1 {
				t.Errorf("tool calls=%d completions=%d requests=%d, want 1 1 1", started, stopped, mock.count())
			}
			if strings.Contains(logs.String(), "rejected") {
				t.Errorf("an accepted stream was logged as rejected: %s", logs.String())
			}
		})
	}
}

// The sniff of a headerless body reads no more than one event, and hands every
// byte it read back to the parser.
func TestFirstSSEEventSniffIsBoundedAndReplayed(t *testing.T) {
	long := "data: {\"type\":\"response.created\",\"pad\":\"" + strings.Repeat("x", 100<<10) + "\"}\n"
	rest := "\ndata: {\"type\":\"response.completed\"}\n\n"
	prefix, remainder, why := readFirstSSEEvent(strings.NewReader(long + rest))
	if why != "" || string(prefix) != long {
		t.Fatalf("why=%q prefix=%d bytes, want the whole first line", why, len(prefix))
	}
	tail, _ := io.ReadAll(remainder)
	if string(tail) != rest {
		t.Errorf("remainder not replayed intact: %q", tail)
	}

	endless := io.MultiReader(strings.NewReader("data: "), neverEnding('y'))
	prefix, _, why = readFirstSSEEvent(endless)
	if why != "line_too_long" || len(prefix) > sniffLineLimit+8192 {
		t.Errorf("why=%q after %d bytes, want line_too_long within the limit", why, len(prefix))
	}
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

// Being read as a stream is not success. Whatever let the body in (the header,
// or the first event of a headerless body), a malformed event, a stream that
// ends without response.completed, an interruption and oversized input all
// end the request with an error, and no tool call or completion is released.
func TestProductionStreamStillFailsClosedAfterTheContentTypeCheck(t *testing.T) {
	call := callEvents("c1", "http_get", ProductionNamespace, `{"url":"http://192.0.2.1/"}`, 0)
	created := `{"type":"response.created","response":{"status":"in_progress"}}`
	hugeLine := `{"type":"response.output_text.delta","delta":"` + strings.Repeat("z", 3<<20) + `"}`
	var flood []string
	for i := 0; i < 12; i++ {
		flood = append(flood, `{"type":"response.created","response":{"pad":"`+strings.Repeat("p", 1<<20)+`"}}`)
	}
	cases := []struct {
		name   string
		events []string
		raw    string // appended verbatim after the events
		cut    bool
	}{
		{name: "malformed event after a valid first one", events: []string{created}, raw: "data: {\"type\":\n\n"},
		{name: "ends without response.completed", events: append([]string{created}, call...)},
		{name: "only the first event", events: []string{created}},
		{name: "connection cut after the call", events: append([]string{created}, call...), cut: true},
		{name: "connection cut inside the arguments", events: append([]string{created}, call[:2]...), cut: true},
		{name: "one line over the parser limit", events: append(append([]string{created}, call...), hugeLine, completedEvent)},
		{name: "stream over the total limit", events: append(append(append([]string{created}, call...), flood...), completedEvent)},
		{name: "completed with a failed status", events: append(append([]string{created}, call...), `{"type":"response.completed","response":{"status":"failed","usage":{"input_tokens":1,"output_tokens":1}}}`)},
	}
	for _, contentType := range []string{"text/event-stream", ""} {
		for _, c := range cases {
			label := c.name + ", header " + map[bool]string{true: "present", false: "absent"}[contentType != ""]
			t.Run(label, func(t *testing.T) {
				logs := captureLog(t)
				mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
					writeBody(w, contentType, sseBody(c.events...)+c.raw)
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
					t.Fatal("an invalid stream was treated as a successful response")
				}
				e := apiError(t, err)
				if e.BodyShape == "unexpected_content_type" || e.BodyShape == "" {
					t.Errorf("the stream was let in, so the failure must be a stream failure: %+v", e)
				}
				if mock.count() != 1 {
					t.Errorf("requests=%d, want one", mock.count())
				}
				for _, ev := range events {
					if ev.Type == llm.SEToolUseStart || ev.Type == llm.SEToolInputJSON || ev.Type == llm.SEMessageStop {
						t.Errorf("a tool call or completion was released: %+v", ev.Type)
					}
				}
				if log := logs.String(); strings.Contains(log, "zzzzzzzz") || strings.Contains(log, "pppppppp") || strings.Contains(log, diagToken) || len(log) > 4096 {
					t.Errorf("stream content in the log (%d bytes)", len(log))
				}
				t.Logf("kind=%s shape=%s", e.Kind, e.BodyShape)
			})
		}
	}
}

// A headerless body cut before its first event is complete is refused at the
// content-type check, with the label that says so.
func TestProductionHeaderlessBodyCutInsideTheFirstEvent(t *testing.T) {
	mock, client := newMockPlanRoute(t, func(_ int, _ capturedPlanRequest, w http.ResponseWriter) {
		writeBody(w, "", `data: {"type":"response.created","response":{"instructions":"`+diagBodySecret)
		w.(http.Flusher).Flush()
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			conn.Close()
		}
	})
	events, err := collect(productionProvider(t, client, nil), context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("go")}, Tools: productionTools})
	if err == nil || len(events) != 0 || mock.count() != 1 {
		t.Fatalf("err=%v events=%d requests=%d", err, len(events), mock.count())
	}
	e := apiError(t, err)
	if e.BodyShape != "unexpected_content_type" || e.ContentTypeHeader != "absent" || e.MediaType != "missing" || e.BodyFormat != "sse" || e.StreamStart != "line_not_terminated" {
		t.Errorf("labels: %+v", e)
	}
	if strings.Contains(fmt.Sprintf("%+v", e), diagBodySecret) {
		t.Errorf("body text in the error: %+v", e)
	}
}
