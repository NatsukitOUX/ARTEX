package capture

import (
	"net/http"
	"strings"
)

const MaxBody = 64 << 10

// SafeHeaderName is deliberately narrow; unknown fields may contain secrets.
func SafeHeaderName(name string) bool {
	switch strings.ToLower(name) {
	case "accept", "accept-encoding", "content-type", "content-length", "user-agent", "cache-control", "date", "server", "etag", "last-modified":
		return true
	}
	return false
}

// Exchange carries only HTTP observed by the scoped egress proxy. Ownership is
// deliberately absent; the private ingress derives it from the runner lease.
type Exchange struct {
	ID              string      `json:"id"`
	Method          string      `json:"method"`
	URL             string      `json:"url"`
	Status          int         `json:"status"`
	RequestHeaders  http.Header `json:"request_headers"`
	ResponseHeaders http.Header `json:"response_headers"`
	RequestBody     []byte      `json:"request_body"`
	ResponseBody    []byte      `json:"response_body"`
	Complete        bool        `json:"complete"`
	Reason          string      `json:"reason,omitempty"`
}
