package sandbox

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

type receiptBackend struct {
	Backend
	calls atomic.Int32
	fail  bool
}

func (b *receiptBackend) Exec(context.Context, string, ExecRequest) (ExecResponse, error) {
	b.calls.Add(1)
	if b.fail {
		return ExecResponse{}, errors.New("synthetic lost acknowledgement")
	}
	return ExecResponse{Stdout: "synthetic output", WorkerID: "worker-real-fixture", ProxyID: "proxy-real-fixture", BackendExecutionID: "exec-real-fixture"}, nil
}
func executionFixture(t *testing.T) (*ExecutionStore, string, ExecRequest) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "receipts.sqlite")
	s, err := OpenExecutionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path, ExecRequest{Argv: []string{"true"}, TimeoutMS: 1000, Workdir: "/workspace"}
}
func TestExecutionConcurrentStartPersistsOneWinner(t *testing.T) {
	s, path, req := executionFixture(t)
	other, err := OpenExecutionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	r, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	b := &receiptBackend{}
	var wg sync.WaitGroup
	var winners atomic.Int32
	for i := range 24 {
		wg.Go(func() {
			store := s
			if i%2 == 0 {
				store = other
			}
			out, err := store.Execute(t.Context(), "task-a", r.ID, req, b)
			if err == nil {
				winners.Add(1)
				if out.ExecutionID != r.ID {
					t.Error("missing runner ID")
				}
			} else if !errors.Is(err, ErrExecutionConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if b.calls.Load() != 1 || winners.Load() != 1 {
		t.Fatalf("backend=%d winners=%d", b.calls.Load(), winners.Load())
	}
	got, err := other.Get(t.Context(), "task-a", r.ID)
	if err != nil || got.State != "completed" || got.WorkerID == "" || got.ProxyID == "" || got.BackendExecutionID == "" || got.ResponseDigest == "" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := other.Execute(t.Context(), "task-a", r.ID, req, b); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if _, err := other.Cancel(t.Context(), "task-a", r.ID); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
}
func TestExecutionCancelStartRace(t *testing.T) {
	s, _, req := executionFixture(t)
	b := &receiptBackend{}
	for range 24 {
		r, err := s.Reserve(t.Context(), "task-a", t.Name()+"-"+uuid.NewString(), req)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := s.Execute(t.Context(), "task-a", r.ID, req, b)
			if err != nil && !errors.Is(err, ErrExecutionConflict) {
				t.Error(err)
			}
		})
		wg.Go(func() {
			_, err := s.Cancel(t.Context(), "task-a", r.ID)
			if err != nil && !errors.Is(err, ErrExecutionConflict) {
				t.Error(err)
			}
		})
		wg.Wait()
		got, err := s.Get(t.Context(), "task-a", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != "not_executed" && got.State != "completed" {
			t.Fatalf("%+v", got)
		}
		if _, err := s.Execute(t.Context(), "task-a", r.ID, req, b); !errors.Is(err, ErrExecutionConflict) {
			t.Fatal(err)
		}
	}
}
func TestExecutionLostAcknowledgementRemainsUncertain(t *testing.T) {
	s, path, req := executionFixture(t)
	b := &receiptBackend{fail: true}
	r, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(t.Context(), "task-a", r.ID, req, b); err == nil {
		t.Fatal("expected interruption")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenExecutionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	got, err := recovered.Get(t.Context(), "task-a", r.ID)
	if err != nil || got.State != "started" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := recovered.Cancel(t.Context(), "task-a", r.ID); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if _, err := recovered.Execute(t.Context(), "task-a", r.ID, req, b); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if b.calls.Load() != 1 {
		t.Fatal("uncertain operation replayed")
	}
}
func TestExecutionRequestOwnershipAndHTTPAuth(t *testing.T) {
	s, _, req := executionFixture(t)
	b := &receiptBackend{}
	rs, err := NewDurableRunnerServer("synthetic-runner-token", "test", b, s)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(rs.Handler())
	defer server.Close()
	c := NewClient(server.URL, "synthetic-runner-token")
	r, err := c.ReserveExecution(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := c.ReserveExecution(t.Context(), "task-a", "intent-1", req)
	if err != nil || duplicate.ID != r.ID {
		t.Fatalf("duplicate=%+v %v", duplicate, err)
	}
	if _, err := NewClient(server.URL, "forged").Execution(t.Context(), "task-a", r.ID); !errors.Is(err, ErrUnauthorized) {
		t.Fatal(err)
	}
	if _, err := c.Execution(t.Context(), "task-b", r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	changed := req
	changed.Argv = []string{"false"}
	if _, err := c.ReserveExecution(t.Context(), "task-a", "intent-1", changed); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if _, err := c.StartExecution(t.Context(), "task-a", r.ID, changed); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if _, err := c.StartExecution(t.Context(), "task-b", r.ID, req); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	cancelled, err := c.CancelExecution(t.Context(), "task-a", r.ID)
	if err != nil || cancelled.State != "not_executed" {
		t.Fatalf("%+v %v", cancelled, err)
	}
	if _, err := c.StartExecution(t.Context(), "task-a", r.ID, req); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if b.calls.Load() != 0 {
		t.Fatal("rejected request entered backend")
	}
}

func TestExecutionPersistenceFailureNeverEntersBackend(t *testing.T) {
	s, _, req := executionFixture(t)
	b := &receiptBackend{}
	receipt, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(t.Context(), "task-a", receipt.ID, req, b); err == nil {
		t.Fatal("closed ledger admitted execution")
	}
	if b.calls.Load() != 0 {
		t.Fatal("backend entered without durable fence")
	}
}

func TestExecutionNormalizesBeforeHashAndRejectsChangedScope(t *testing.T) {
	s, _, req := executionFixture(t)
	req.TimeoutMS = 0
	req.Workdir = ""
	receipt, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateExecRequest(&req); err != nil {
		t.Fatal(err)
	}
	normalized, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil || normalized.ID != receipt.ID {
		t.Fatalf("normalization changed admission: %+v %v", normalized, err)
	}
	changed := req
	changed.ScopeCIDRs = []string{"192.0.2.1/32"}
	if _, err = s.Execute(t.Context(), "task-a", receipt.ID, changed, &receiptBackend{}); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
}

func TestExecutionCompletionWriteFailureRetainsFence(t *testing.T) {
	s, _, req := executionFixture(t)
	b := &receiptBackend{}
	receipt, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`CREATE TRIGGER fail_completion BEFORE UPDATE ON executions WHEN NEW.state='completed' BEGIN SELECT RAISE(FAIL,'synthetic storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Execute(t.Context(), "task-a", receipt.ID, req, b); err == nil {
		t.Fatal("reported completion without durable acknowledgement")
	}
	got, err := s.Get(t.Context(), "task-a", receipt.ID)
	if err != nil || got.State != "started" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err = s.Execute(t.Context(), "task-a", receipt.ID, req, b); !errors.Is(err, ErrExecutionConflict) {
		t.Fatal(err)
	}
	if b.calls.Load() != 1 {
		t.Fatal("completion storage failure replayed operation")
	}
}

func TestExecutionResponseDigestVerifiesReturnedResult(t *testing.T) {
	s, _, req := executionFixture(t)
	receipt, err := s.Reserve(t.Context(), "task-a", "intent-1", req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Execute(t.Context(), "task-a", receipt.ID, req, &receiptBackend{})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err = s.Get(t.Context(), "task-a", receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := ExecResponseDigest(out)
	if err != nil || digest != receipt.ResponseDigest {
		t.Fatal("reply integrity mismatch", err)
	}
	out.Stdout += "tampered"
	digest, err = ExecResponseDigest(out)
	if err != nil || digest == receipt.ResponseDigest {
		t.Fatal("output mutation not detected", err)
	}
}
