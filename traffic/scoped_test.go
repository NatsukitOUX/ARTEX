package traffic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// The execution an exclusive proxy session delivered an exchange for is fixed
// by the validator's answer, stored with the exchange and never changed.
func TestScopedIngestBindsExecutionFromRunnerOnly(t *testing.T) {
	tr, dir := openTraffic(t)
	const execA, execB = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	type recorded struct {
		lease    ScopedLease
		exchange string
		digest   string
	}
	var records []recorded
	refuse := false
	h := tr.ScopedSessionIngestHandler(func(_ context.Context, token string) (ScopedLease, error) {
		switch token {
		case "session-a":
			return ScopedLease{TaskID: "7", ExecutionID: execA}, nil
		case "session-b":
			return ScopedLease{TaskID: "7", ExecutionID: execB}, nil
		case "shared":
			return ScopedLease{TaskID: "7"}, nil
		}
		return ScopedLease{}, errors.New("unknown capability")
	}, func(_ context.Context, lease ScopedLease, exchangeID, digest string, _ bool) error {
		if refuse {
			return errors.New("lineage store unavailable")
		}
		records = append(records, recorded{lease, exchangeID, digest})
		return nil
	})
	post := func(token string, e capture.Exchange, headers map[string]string) int {
		t.Helper()
		body, _ := json.Marshal(e)
		r := httptest.NewRequest(http.MethodPost, "/exchange", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	e := scopedFixture()
	// Identity headers from the sender are ignored; the runner said execution A.
	if code := post("session-a", e, map[string]string{"X-Execution-ID": execB, "X-Task-ID": "9"}); code != http.StatusCreated {
		t.Fatalf("first delivery: %d", code)
	}
	owner, scoped, err := tr.ScopedOwner(t.Context(), e.ID)
	if err != nil || !scoped || owner.TaskID != "7" || owner.ExecutionID != execA || len(owner.Digest) != 64 {
		t.Fatalf("owner=%+v scoped=%v err=%v", owner, scoped, err)
	}
	if len(records) != 1 || records[0].lease.ExecutionID != execA || records[0].exchange != e.ID || records[0].digest != owner.Digest {
		t.Fatalf("lineage recorder saw %+v", records)
	}
	// Identical redelivery is idempotent and reaches the recorder again.
	if code := post("session-a", e, nil); code != http.StatusOK || len(records) != 2 {
		t.Fatalf("redelivery: %d records=%d", code, len(records))
	}
	// Another execution, or the task-shared proxy, cannot take the exchange.
	for _, token := range []string{"session-b", "shared"} {
		if code := post(token, e, nil); code != http.StatusBadRequest {
			t.Fatalf("%s re-attributed the exchange: %d", token, code)
		}
	}
	if code := post("forged", e, nil); code != http.StatusUnauthorized {
		t.Fatalf("forged capability: %d", code)
	}
	if _, err := tr.db.Exec(`UPDATE scoped_exchange_owners SET execution_id=? WHERE exchange_id=?`, execB, e.ID); err == nil {
		t.Fatal("owner row was mutable")
	}
	if len(records) != 2 {
		t.Fatalf("refused deliveries reached the lineage recorder: %+v", records)
	}
	// A task-shared proxy delivery carries no execution and is not recorded.
	shared := scopedFixture()
	shared.ID = "scoped-fedcba9876543210fedcba9876543210"
	if code := post("shared", shared, nil); code != http.StatusCreated || len(records) != 2 {
		t.Fatalf("shared delivery: %d records=%d", code, len(records))
	}
	if owner, _, _ := tr.ScopedOwner(t.Context(), shared.ID); owner.ExecutionID != "" {
		t.Fatalf("shared delivery gained an execution: %+v", owner)
	}
	// When the lineage store refuses, the proxy is told; the exchange stays
	// stored with its execution but has no lineage row to verify against.
	refuse = true
	unrecorded := scopedFixture()
	unrecorded.ID = "scoped-00112233445566778899aabbccddeeff"
	if code := post("session-b", unrecorded, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("lineage failure was not reported: %d", code)
	}
	// The association survives reopening the index.
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if owner, scoped, err := reopened.ScopedOwner(t.Context(), e.ID); err != nil || !scoped || owner.ExecutionID != execA {
		t.Fatalf("owner after reopen=%+v scoped=%v err=%v", owner, scoped, err)
	}
}

// The ingest applies the credential screen itself: it does not rely on the
// proxy having applied it.
func TestScopedIngestScreensQueryAndBody(t *testing.T) {
	tr, _ := openTraffic(t)
	n := 0
	record := func(mut func(*capture.Exchange)) error {
		t.Helper()
		e := scopedFixture()
		n++
		e.ID = fmt.Sprintf("scoped-%032x", n)
		mut(&e)
		_, _, err := tr.recordScopedOwned(context.Background(), "task-a", "", e)
		return err
	}
	form := func(e *capture.Exchange) {
		e.RequestHeaders = http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	}
	if err := record(func(e *capture.Exchange) { e.URL += "?id=7&sort=name" }); err != nil {
		t.Fatalf("clean query refused: %v", err)
	}
	var withQuery string
	if err := record(func(e *capture.Exchange) {
		e.Method, e.URL = "POST", e.URL+"?v=2"
		form(e)
		e.RequestBody = []byte("name=alice&text=hello")
		withQuery = e.ID
	}); err != nil {
		t.Fatalf("clean body refused: %v", err)
	}
	req, _, err := tr.Get(withQuery)
	if err != nil || !strings.Contains(req, "?v=2") || !strings.Contains(req, "name=alice&text=hello") {
		t.Fatalf("stored request %q err=%v", req, err)
	}
	refused := map[string]func(*capture.Exchange){
		"sensitive query":     func(e *capture.Exchange) { e.URL += "?access_token=abc" },
		"opaque query value":  func(e *capture.Exchange) { e.URL += "?v=" + strings.Repeat("k", 40) },
		"bare question mark":  func(e *capture.Exchange) { e.URL += "?" },
		"sensitive form body": func(e *capture.Exchange) { form(e); e.RequestBody = []byte("password=x") },
		"untyped body":        func(e *capture.Exchange) { e.RequestBody = []byte("name=alice") },
		"text body": func(e *capture.Exchange) {
			e.RequestHeaders = http.Header{"Content-Type": {"text/plain"}}
			e.RequestBody = []byte("x")
		},
		"body on incomplete": func(e *capture.Exchange) {
			form(e)
			e.RequestBody = []byte("name=a")
			e.Complete, e.Reason = false, "interrupted HTTP body"
		},
		"query on incomplete": func(e *capture.Exchange) { e.URL += "?id=7"; e.Complete, e.Reason = false, "interrupted HTTP body" },
		"userinfo":            func(e *capture.Exchange) { e.URL = strings.Replace(e.URL, "http://", "http://u:p@", 1) },
		"fragment":            func(e *capture.Exchange) { e.URL += "#x" },
	}
	for name, mut := range refused {
		if err := record(mut); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
