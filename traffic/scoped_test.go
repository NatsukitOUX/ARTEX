package traffic

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/capture"
)

func scopedFixture() capture.Exchange {
	return capture.Exchange{ID: "scoped-0123456789abcdef0123456789abcdef", Method: "GET", URL: "http://evidence.test/proof", Status: 200,
		RequestHeaders: http.Header{"Accept": {"*/*"}}, ResponseHeaders: http.Header{"Content-Type": {"text/plain"}}, ResponseBody: []byte("SYNTHETIC_PROOF"), Complete: true}
}

func TestScopedExchangeSurvivesRecorderRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traffic")
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := scopedFixture()
	if _, err := tr.RecordScoped(t.Context(), "task-a", e); err != nil {
		t.Fatal(err)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	owner, scoped, err := restarted.ScopedOwner(t.Context(), e.ID)
	if err != nil || !scoped || owner.TaskID != "task-a" || !owner.Complete {
		t.Fatalf("restarted owner=%+v scoped=%v err=%v", owner, scoped, err)
	}
	if replay, err := restarted.RecordScoped(t.Context(), "task-a", e); err != nil || !replay {
		t.Fatalf("restarted replay=%v err=%v", replay, err)
	}
	if _, err := restarted.DeleteHost("evidence.test"); err != nil {
		t.Fatal(err)
	}
	if _, scoped, err := restarted.ScopedOwner(t.Context(), e.ID); err != nil || scoped {
		t.Fatalf("deleted exchange kept owner: scoped=%v err=%v", scoped, err)
	}
}

func TestScopedIngestOwnershipReplayAndIncomplete(t *testing.T) {
	tr, _ := openTraffic(t)
	h := tr.ScopedIngestHandler(func(_ context.Context, token string) (string, error) {
		if token == "proxy-a" {
			return "task-a", nil
		}
		if token == "proxy-b" {
			return "task-b", nil
		}
		return "", context.Canceled
	})
	send := func(token string, e capture.Exchange) int {
		t.Helper()
		raw, _ := json.Marshal(e)
		r := httptest.NewRequest(http.MethodPost, "/exchange", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Task-ID", "task-b") // deliberately untrusted worker-style claim
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	e := scopedFixture()
	if got := send("forged", e); got != http.StatusUnauthorized {
		t.Fatalf("forged token: %d", got)
	}
	forgedBody, _ := json.Marshal(e)
	forgedBody = append(forgedBody[:len(forgedBody)-1], []byte(`,"task_id":"task-b"}`)...)
	forgedReq := httptest.NewRequest(http.MethodPost, "/exchange", bytes.NewReader(forgedBody))
	forgedReq.Header.Set("Authorization", "Bearer proxy-a")
	forgedResp := httptest.NewRecorder()
	h.ServeHTTP(forgedResp, forgedReq)
	if forgedResp.Code != http.StatusBadRequest {
		t.Fatalf("worker task_id accepted: %d", forgedResp.Code)
	}
	if got := send("proxy-a", e); got != http.StatusCreated {
		t.Fatalf("first ingest: %d", got)
	}
	if got := send("proxy-a", e); got != http.StatusOK {
		t.Fatalf("replay: %d", got)
	}
	if got := send("proxy-b", e); got == http.StatusOK || got == http.StatusCreated {
		t.Fatalf("cross-task replay accepted: %d", got)
	}
	changed := e
	changed.ResponseBody = []byte("FORGED")
	if got := send("proxy-a", changed); got == http.StatusOK || got == http.StatusCreated {
		t.Fatalf("modified replay accepted: %d", got)
	}
	owner, scoped, err := tr.ScopedOwner(context.Background(), e.ID)
	if err != nil || !scoped || owner.TaskID != "task-a" || !owner.Complete {
		t.Fatalf("owner=%+v scoped=%v err=%v", owner, scoped, err)
	}
	req, resp, err := tr.Get(e.ID)
	if err != nil || !strings.Contains(req, "GET /proof") || !strings.Contains(resp, "SYNTHETIC_PROOF") {
		t.Fatalf("stored pair req=%q resp=%q err=%v", req, resp, err)
	}
	incomplete := e
	incomplete.ID = "scoped-fedcba9876543210fedcba9876543210"
	incomplete.Complete, incomplete.Reason = false, "interrupted HTTP body"
	if got := send("proxy-a", incomplete); got != http.StatusCreated {
		t.Fatalf("incomplete ingest: %d", got)
	}
	owner, scoped, err = tr.ScopedOwner(context.Background(), incomplete.ID)
	if err != nil || !scoped || owner.Complete {
		t.Fatalf("incomplete owner=%+v err=%v", owner, err)
	}
	withSecret := e
	withSecret.ID = "scoped-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	withSecret.RequestHeaders = http.Header{"Authorization": {"Bearer oauth-secret"}}
	if got := send("proxy-a", withSecret); got == http.StatusCreated {
		t.Fatal("sensitive header accepted")
	}
	oversized := e
	oversized.ID = "scoped-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	oversized.ResponseBody = bytes.Repeat([]byte("x"), MaxCaptureBody+1)
	if got := send("proxy-a", oversized); got == http.StatusCreated {
		t.Fatal("oversized capture accepted")
	}
}
