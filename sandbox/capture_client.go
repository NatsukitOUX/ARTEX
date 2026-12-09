package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"
)

// UnixExchangeSink can only reach the proxy-only socket mounted by the runner.
// Its token is supplied to the proxy container, never the worker container.
type UnixExchangeSink struct {
	Socket string
	Token  string
	Client *http.Client
}

func NewUnixExchangeSink(socket, token string) *UnixExchangeSink {
	return &UnixExchangeSink{Socket: socket, Token: token, Client: &http.Client{Timeout: 3 * time.Second,
		Transport: &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}}}
}

func (s *UnixExchangeSink) Capture(ctx context.Context, e ScopedExchange) error {
	if s == nil || s.Socket == "" || s.Token == "" {
		return errors.New("capture sink unavailable")
	}
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(body) > 2*MaxCaptureBody+(32<<10) {
		return errors.New("capture event too large")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://capture.local/exchange", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return errors.New("capture rejected")
	}
	return nil
}
