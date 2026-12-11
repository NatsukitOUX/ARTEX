package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The scoped proxy keeps a query string and a form or JSON body in a complete
// capture when they pass the credential screen, and drops both (incomplete)
// when they do not.
func TestScopedProxyKeepsScreenedQueryAndBody(t *testing.T) {
	var seen []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		_, _ = io.WriteString(w, "SYNTHETIC_REPLY")
	}))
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
	do := func(method, path, contentType, body string) ScopedExchange {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, target.URL+path, rd)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		reply, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(reply) != "SYNTHETIC_REPLY" {
			t.Fatalf("%s %s: the request did not reach the target unchanged: %q", method, path, reply)
		}
		collector.mu.Lock()
		defer collector.mu.Unlock()
		return collector.events[len(collector.events)-1]
	}
	const form, jsonType = "application/x-www-form-urlencoded", "application/json"
	kept := []struct{ method, path, ct, body string }{
		{"GET", "/items?id=7&sort=name", "", ""},
		{"GET", "/search?q=%27+OR+1%3D1--", "", ""},
		{"POST", "/comment", form, "name=alice&text=hello"},
		{"POST", "/api?v=2", jsonType, `{"name":"alice","n":[1,2]}`},
		{"PUT", "/item/3", jsonType, `{"title":"x"}`},
	}
	for _, c := range kept {
		e := do(c.method, c.path, c.ct, c.body)
		u, _ := url.Parse(e.URL)
		want, _ := url.Parse(target.URL + c.path)
		if !e.Complete || e.Reason != "" || u.RequestURI() != want.RequestURI() || string(e.RequestBody) != c.body || string(e.ResponseBody) != "SYNTHETIC_REPLY" {
			t.Fatalf("%s %s: capture %+v", c.method, c.path, e)
		}
	}
	dropped := []struct{ method, path, ct, body, leak string }{
		{"GET", "/login?user=a&password=hunter2", "", "", "hunter2"},
		{"GET", "/cb?state=1&code=4/abc", "", "", "4/abc"},
		{"GET", "/x?v=" + strings.Repeat("k", 40), "", "", "kkkk"},
		{"POST", "/login", form, "user=a&password=hunter2", "hunter2"},
		{"POST", "/login?id=5", jsonType, `{"user":"a","token":"t0p"}`, "t0p"},
		{"POST", "/upload?id=5", "text/plain", "free text", "free text"},
		{"POST", "/upload", "multipart/form-data; boundary=b", "--b--", "--b--"},
		{"POST", "/big", form, "text=" + strings.Repeat("a b ", MaxCaptureBody/4+10), "a b a b"},
	}
	for _, c := range dropped {
		e := do(c.method, c.path, c.ct, c.body)
		if e.Complete || e.Reason == "" || len(e.RequestBody) != 0 || strings.Contains(e.URL, "?") || strings.Contains(e.URL, c.leak) {
			t.Fatalf("%s %s: capture kept a refused part: complete=%v reason=%q url=%q body=%d", c.method, c.path, e.Complete, e.Reason, e.URL, len(e.RequestBody))
		}
	}
	// Screening changes what is recorded, never what is sent.
	if len(seen) != len(kept)+len(dropped) || !strings.Contains(seen[len(kept)], "password=hunter2") {
		t.Fatalf("target saw %d requests: %.200v", len(seen), seen)
	}
}

// A target that answers without reading the request body must not change
// what is recorded: the body is read before it is forwarded.
func TestScopedProxyRecordsBodyWhenTargetAnswersEarly(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "EARLY") }))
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
	// Small enough to be written whole even though the target never reads it.
	body := strings.Repeat("t=hello+world&", 150) + "z=1"
	for i := 0; i < 200; i++ {
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(purl)}}
		req, _ := http.NewRequest("POST", target.URL+"/early?id=7", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	collector.mu.Lock()
	defer collector.mu.Unlock()
	if len(collector.events) != 200 {
		t.Fatalf("captures: %d", len(collector.events))
	}
	for i, e := range collector.events {
		if !e.Complete || string(e.RequestBody) != body || !strings.HasSuffix(e.URL, "/early?id=7") {
			t.Fatalf("request %d: complete=%v reason=%q body=%d of %d url=%s", i, e.Complete, e.Reason, len(e.RequestBody), len(body), e.URL)
		}
	}
}

// A body of unknown length is forwarded untouched and never recorded.
func TestScopedProxyDoesNotRecordChunkedBody(t *testing.T) {
	var got string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		_, _ = io.WriteString(w, "OK")
	}))
	defer target.Close()
	policy, _ := NewEgressPolicy("task-a", nil, []string{"127.0.0.1/32"}, nil)
	collector := &captureCollector{}
	ep := NewEgressProxy(policy)
	ep.Capture = collector
	proxy := httptest.NewServer(ep)
	defer proxy.Close()
	purl, _ := url.Parse(proxy.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(purl)}}
	req, _ := http.NewRequest("POST", target.URL+"/chunked", io.NopCloser(strings.NewReader("name=alice")))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	collector.mu.Lock()
	defer collector.mu.Unlock()
	if got != "name=alice" || len(collector.events) != 1 || collector.events[0].Complete || len(collector.events[0].RequestBody) != 0 {
		t.Fatalf("target got %q; capture %+v", got, collector.events)
	}
}
