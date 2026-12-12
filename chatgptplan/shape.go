package chatgptplan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
)

// LabelUnauthorizedBeforeRefresh labels the request that was answered 401
// before the one token refresh and the second request.
const LabelUnauthorizedBeforeRefresh = "unauthorized_before_refresh"

// A response shape is what one response from the plan route looked like
// without any of its content: the status, how the exchange ended, and the
// runs of stream event types with their counts and sizes. Shapes recorded
// from live responses are what the conformance tests are written against,
// instead of the documentation alone.

// Outcomes of a response shape.
const (
	ShapeCompleted = "completed"
	ShapeRejected  = "rejected"
	ShapeFailed    = "failed"
)

// ShapeEvent is a run of consecutive stream events of one type.
type ShapeEvent struct {
	Type  string `json:"t"`
	Count int    `json:"n"`
	Bytes int64  `json:"b"`
}

// ResponseShape holds only counts, sizes, the HTTP status and fixed labels.
type ResponseShape struct {
	HTTPStatus int          `json:"http_status"`
	Outcome    string       `json:"outcome"`
	Label      string       `json:"label,omitempty"`
	EventCount int          `json:"event_count"`
	TotalBytes int64        `json:"total_bytes"`
	Events     []ShapeEvent `json:"events,omitempty"`
}

// maxShapeRuns bounds the runs kept for one response. A response with more
// keeps the first ones; its totals still count everything.
const maxShapeRuns = 512

var shapeEventType = regexp.MustCompile(`^[a-z0-9_.]{1,96}$`)

// shapeTap reads a response stream through to the parser and notes, for each
// data line, the event type and the size of the line. It keeps no line.
type shapeTap struct {
	src io.Reader
	// partial is the start of the line being read, at most maxShapeLine
	// bytes of it; lineLen is the line's whole length so far.
	partial []byte
	lineLen int
	runs    []ShapeEvent
	events  int
	bytes   int64
}

func (t *shapeTap) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 {
		t.bytes += int64(n)
		t.feed(p[:n])
	}
	if err != nil && t.lineLen > 0 {
		t.line()
	}
	return n, err
}

// maxShapeLine bounds what is buffered of one line to find its type. The
// type field comes first in every event of the route; of a longer line only
// the start is looked at, and its whole length is still counted.
const maxShapeLine = 64 << 10

func (t *shapeTap) feed(chunk []byte) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		part := chunk
		if i >= 0 {
			part = chunk[:i]
		}
		if room := maxShapeLine - len(t.partial); room > 0 {
			t.partial = append(t.partial, part[:min(len(part), room)]...)
		}
		t.lineLen += len(part)
		if i < 0 {
			return
		}
		t.line()
		chunk = chunk[i+1:]
	}
}

// line accounts for the buffered line and forgets it.
func (t *shapeTap) line() {
	line, size := bytes.TrimSpace(t.partial), t.lineLen
	t.partial, t.lineLen = t.partial[:0], 0
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	var e struct {
		Type string `json:"type"`
	}
	kind := "other"
	if json.Unmarshal(payload, &e) == nil && shapeEventType.MatchString(e.Type) {
		kind = e.Type
	} else if m := shapeTypePrefix.FindSubmatch(payload); m != nil && size > maxShapeLine {
		// A line too long to hold whole: the type is still at its start.
		kind = string(m[1])
	}
	t.events++
	if n := len(t.runs); n > 0 && t.runs[n-1].Type == kind {
		t.runs[n-1].Count++
		t.runs[n-1].Bytes += int64(size)
		return
	}
	if len(t.runs) < maxShapeRuns {
		t.runs = append(t.runs, ShapeEvent{Type: kind, Count: 1, Bytes: int64(size)})
	}
}

var shapeTypePrefix = regexp.MustCompile(`^\{"type":"([a-z0-9_.]{1,96})"`)

func (t *shapeTap) shape() ResponseShape {
	return ResponseShape{EventCount: t.events, TotalBytes: t.bytes, Events: append([]ShapeEvent(nil), t.runs...)}
}

// FailureLabel is the fixed label of a failed model request, for the usage
// ledger: the error's classification, never its text.
func FailureLabel(err error) string {
	var api *APIError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &api) && api.Kind != "":
		return string(api.Kind)
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "unclassified"
}

// RetryableTemporary reports whether err is a temporary condition of the
// route that was answered at the HTTP level, before any of a response: a 503
// that is not a quota, permission or authentication refusal. A failure inside
// a stream (status 200), a rate or usage limit, and a transport failure are
// not retryable: part of a response may have been produced, or the owner has
// to decide.
func RetryableTemporary(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Kind == KindTemporary && api.Status == http.StatusServiceUnavailable
}
