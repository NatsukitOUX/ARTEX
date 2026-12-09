package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type captureCollector struct {
	mu     sync.Mutex
	events []ScopedExchange
	fail   bool
}

func TestRunnerCaptureLeaseAuthenticationAndRevocation(t *testing.T) {
	b := NewDockerBackend(DockerConfig{})
	tc := &taskContainers{taskID: "task-a", proxyID: "proxy-a"}
	token := strings.Repeat("a", 64)
	tc.setCaptureLease(token, time.Now().Add(time.Minute))
	b.tasks[tc.taskID] = tc
	runner, err := NewRunnerServer("runner-secret", "test", b)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(runner.Handler())
	defer srv.Close()
	good := NewClient(srv.URL, "runner-secret")
	if task, err := good.ValidateCaptureLease(t.Context(), token); err != nil || task != "task-a" {
		t.Fatalf("lease task=%q err=%v", task, err)
	}
	if _, err := good.ValidateCaptureLease(t.Context(), strings.Repeat("b", 64)); err == nil {
		t.Fatal("forged lease accepted")
	}
	bad := NewClient(srv.URL, "wrong-runner-secret")
	if _, err := bad.ValidateCaptureLease(t.Context(), token); err == nil {
		t.Fatal("unauthenticated panel validated lease")
	}
	tc.setCaptureLease(token, time.Now().Add(-time.Second))
	if _, err := good.ValidateCaptureLease(t.Context(), token); err == nil {
		t.Fatal("expired lease accepted")
	}
	tc.setCaptureLease("", time.Time{})
	if _, err := good.ValidateCaptureLease(t.Context(), token); err == nil {
		t.Fatal("revoked lease accepted")
	}
}

func (c *captureCollector) Capture(_ context.Context, e ScopedExchange) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return errors.New("ingest unavailable")
	}
	c.events = append(c.events, e)
	return nil
}

func TestScopedHTTPProxyCapturesOnlyApprovedCompleteTraffic(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "SYNTHETIC_REPLY") }))
	defer target.Close()
	policy, err := NewEgressPolicy("task-a", nil, []string{"127.0.0.1/32"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	collector := &captureCollector{}
	ep := NewEgressProxy(policy)
	ep.Capture = collector
	proxy := httptest.NewServer(ep)
	defer proxy.Close()
	purl, _ := url.Parse(proxy.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(purl)}}
	resp, err := client.Get(target.URL + "/proof")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "SYNTHETIC_REPLY" {
		t.Fatalf("body=%q", body)
	}
	collector.mu.Lock()
	if len(collector.events) != 1 || !collector.events[0].Complete || collector.events[0].Status != 200 || string(collector.events[0].ResponseBody) != string(body) {
		t.Fatalf("capture=%+v", collector.events)
	}
	collector.mu.Unlock()
	req, _ := http.NewRequest(http.MethodGet, target.URL+"/secret?oauth=private", nil)
	req.Header.Set("Authorization", "Bearer oauth-private")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	collector.mu.Lock()
	if len(collector.events) != 2 || collector.events[1].Complete || strings.Contains(collector.events[1].URL, "oauth") || collector.events[1].RequestHeaders.Get("Authorization") != "" {
		t.Fatalf("sensitive capture=%+v", collector.events)
	}
	collector.fail = true
	collector.mu.Unlock()
	resp, err = client.Get(target.URL + "/ingest-down")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ingest failure bypassed or blocked approved request: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()
	denied, _ := client.Get("http://192.0.2.1/denied")
	if denied == nil || denied.StatusCode != http.StatusForbidden {
		t.Fatalf("out-of-scope status=%v", denied)
	}
	denied.Body.Close()
}
