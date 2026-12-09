package traffic

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Production Open must not accept an untrusted target certificate merely
// because the client trusts the recorder's separate interception CA.
func TestProductionRecorderRejectsUntrustedUpstreamTLS(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("UNTRUSTED_TARGET_BODY"))
	}))
	defer target.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	recorder, err := Open(t.TempDir(), addr)
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	go func() { _ = recorder.Start() }()
	defer recorder.proxy.Close()
	for i := 0; i < 100; i++ {
		conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	client := proxyClient(t, recorder, "http://"+addr)
	url := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	resp, err := client.Get(url)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatalf("untrusted upstream certificate accepted: status=%d", resp.StatusCode)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("untrusted target received %d HTTP requests", targetHits.Load())
	}
	if count, err := recorder.Count(); err != nil || count != 0 {
		t.Fatalf("untrusted upstream created %d recorded exchanges: %v", count, err)
	}
}

func TestUnverifiedUpstreamFixtureRequiresLoopbackListener(t *testing.T) {
	if _, err := OpenWithUpstreamVerification(t.TempDir(), "0.0.0.0:8788", false); err == nil {
		t.Fatal("unverified upstream TLS accepted a network-facing listener")
	}
}
