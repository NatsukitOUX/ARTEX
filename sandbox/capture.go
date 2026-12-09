package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"

	"github.com/Autumn-27/artex/capture"
)

// ScopedExchange is observed by the task egress proxy after its pinned dial.
// Complete means both HTTP bodies were read in full and no sensitive request
// component was omitted. An incomplete exchange is never finding proof.
type ScopedExchange = capture.Exchange

type ExchangeSink interface {
	Capture(context.Context, ScopedExchange) error
}

const MaxCaptureBody = capture.MaxBody

func newScopedExchangeID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "scoped-" + hex.EncodeToString(b[:]), nil
}

func safeCaptureHeaders(h http.Header) (http.Header, bool) {
	out := make(http.Header)
	sensitive := false
	for k, vals := range h {
		if !capture.SafeHeaderName(k) {
			sensitive = true
		} else {
			out[k] = append([]string(nil), vals...)
		}
	}
	return out, sensitive
}
