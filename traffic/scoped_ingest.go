package traffic

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Autumn-27/artex/capture"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LeaseValidator asks the authenticated runner which current proxy owns a
// capability. The exchange payload has no task ID field to trust.
type LeaseValidator func(context.Context, string) (string, error)

type scopedListener struct {
	net.Listener
	server *http.Server
	once   sync.Once
}

func (l *scopedListener) Close() error {
	var err error
	l.once.Do(func() { _ = l.server.Close(); err = l.Listener.Close() })
	return err
}

// SessionValidator is LeaseValidator for runners that also resolve the
// execution an execution-exclusive proxy session belongs to.
type SessionValidator func(context.Context, string) (ScopedLease, error)

// ExecutionCaptureRecorder persists the exchange-to-execution association
// outside the traffic index. It is called for first deliveries and for
// identical redeliveries, so it must be idempotent. An error is reported to the
// proxy and leaves the association unrecorded, which downstream verification
// treats as missing lineage.
type ExecutionCaptureRecorder func(ctx context.Context, lease ScopedLease, exchangeID, digest string, complete bool) error

func (t *Traffic) ScopedIngestHandler(validate LeaseValidator) http.Handler {
	if validate == nil {
		return t.ScopedSessionIngestHandler(nil, nil)
	}
	return t.ScopedSessionIngestHandler(func(ctx context.Context, token string) (ScopedLease, error) {
		taskID, err := validate(ctx, token)
		return ScopedLease{TaskID: taskID}, err
	}, nil)
}

func (t *Traffic) ScopedSessionIngestHandler(validate SessionValidator, record ExecutionCaptureRecorder) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/exchange" {
			http.NotFound(w, r)
			return
		}
		if validate == nil {
			http.Error(w, "ingest unavailable", http.StatusServiceUnavailable)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		lease, err := validate(r.Context(), strings.TrimPrefix(auth, "Bearer "))
		if err != nil || lease.TaskID == "" || len(lease.TaskID) > 64 || len(lease.ExecutionID) > 64 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		const maxEvent = 2*capture.MaxBody + (32 << 10)
		body, err := io.ReadAll(io.LimitReader(r.Body, maxEvent+1))
		if err != nil || len(body) > maxEvent {
			http.Error(w, "event too large", http.StatusRequestEntityTooLarge)
			return
		}
		var e ScopedExchange
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			http.Error(w, "invalid exchange", http.StatusBadRequest)
			return
		}
		var extra any
		if !errors.Is(dec.Decode(&extra), io.EOF) {
			http.Error(w, "invalid exchange", http.StatusBadRequest)
			return
		}
		replayed, digest, err := t.RecordScopedLease(r.Context(), lease, e)
		if err != nil {
			http.Error(w, "exchange rejected", http.StatusBadRequest)
			return
		}
		if lease.ExecutionID != "" && record != nil {
			if err := record(r.Context(), lease, e.ID, digest, e.Complete); err != nil {
				http.Error(w, "execution lineage not recorded", http.StatusServiceUnavailable)
				return
			}
		}
		if replayed {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
	})
}

// ServeScopedIngest opens a local Unix socket. It exposes no forward-proxy or
// target-dial operation. The caller closes the returned listener on shutdown.
func (t *Traffic) ServeScopedIngest(socket string, validate LeaseValidator) (net.Listener, error) {
	if t == nil || validate == nil {
		return nil, errors.New("scoped ingest unavailable")
	}
	return t.serveScopedIngest(socket, t.ScopedIngestHandler(validate))
}

// ServeScopedSessionIngest is ServeScopedIngest with execution-aware
// validation and an optional lineage recorder.
func (t *Traffic) ServeScopedSessionIngest(socket string, validate SessionValidator, record ExecutionCaptureRecorder) (net.Listener, error) {
	if t == nil || validate == nil {
		return nil, errors.New("scoped ingest unavailable")
	}
	return t.serveScopedIngest(socket, t.ScopedSessionIngestHandler(validate, record))
}

func (t *Traffic) serveScopedIngest(socket string, handler http.Handler) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o711); err != nil {
		return nil, err
	}
	if err := os.Chmod(filepath.Dir(socket), 0o711); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("ingest path is not a Unix socket")
		}
		if err := os.Remove(socket); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0o666); err != nil {
		ln.Close()
		return nil, err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() { _ = srv.Serve(ln) }()
	return &scopedListener{Listener: ln, server: srv}, nil
}
