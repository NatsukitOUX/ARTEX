package sandbox

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

var ErrExecutionConflict = errors.New("execution is blocked or request does not match admission")

// ExecutionReceipt is runner-issued evidence of admission and command completion.
// Completed does not establish that an external HTTP operation succeeded. Started
// is deliberately uncertain: even after restart it must never be dispatched again.
// No argv, environment, output, or credential is retained in this ledger.
type ExecutionReceipt struct {
	ID                 string `json:"id"`
	TaskID             string `json:"task_id"`
	ActionKey          string `json:"action_key"`
	RequestDigest      string `json:"request_digest"`
	State              string `json:"state"`
	WorkerID           string `json:"worker_id,omitempty"`
	ProxyID            string `json:"proxy_id,omitempty"`
	BackendExecutionID string `json:"backend_execution_id,omitempty"`
	ResponseDigest     string `json:"response_digest,omitempty"`
	// CaptureExclusive and CaptureSealed are the runner's persisted statement
	// about the execution-exclusive proxy session; see CaptureSession.
	CaptureExclusive bool   `json:"capture_exclusive,omitempty"`
	CaptureSealed    bool   `json:"capture_sealed,omitempty"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

type ExecutionStore struct{ db *sql.DB }

// OpenExecutionStore requires a persistent, runner-private path, never a worker
// workspace. FULL synchronous commits precede backend entry. No recovery loop
// changes started rows to reserved, even when a worker no longer exists.
func OpenExecutionStore(path string) (*ExecutionStore, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("execution ledger requires an absolute persistent path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Chmod(0600); err != nil {
		f.Close()
		return nil, err
	}
	f.Close()
	d, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	_, err = d.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA busy_timeout=10000;
 CREATE TABLE IF NOT EXISTS executions (
 id TEXT PRIMARY KEY, task_id TEXT NOT NULL, action_key TEXT NOT NULL,
 request_digest TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('reserved','started','completed','not_executed')),
 worker_id TEXT NOT NULL DEFAULT '', proxy_id TEXT NOT NULL DEFAULT '', backend_execution_id TEXT NOT NULL DEFAULT '',
 response_digest TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 UNIQUE(task_id,action_key));`)
	if err != nil {
		d.Close()
		return nil, err
	}
	for _, column := range []string{"capture_exclusive", "capture_sealed"} {
		var present int
		if err = d.QueryRow(`SELECT count(*) FROM pragma_table_info('executions') WHERE name=?`, column).Scan(&present); err == nil && present == 0 {
			_, err = d.Exec(`ALTER TABLE executions ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`)
		}
		if err != nil {
			d.Close()
			return nil, err
		}
	}
	return &ExecutionStore{db: d}, nil
}

func (s *ExecutionStore) Close() error { return s.db.Close() }

func executionDigest(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ExecRequestDigest hashes the normalized request used by the runner, including
// argv, environment, deadline and egress scope. Callers must normalize first.
func ExecRequestDigest(req ExecRequest) (string, error) { return executionDigest(req) }

// ExecResponseDigest excludes the runner admission ID, which is already the
// receipt's primary key. It includes backend IDs, stdout/stderr and exit state;
// it is NOT an HTTP capture body digest.
func ExecResponseDigest(response ExecResponse) (string, error) {
	response.ExecutionID = ""
	return executionDigest(response)
}

func (s *ExecutionStore) Reserve(ctx context.Context, taskID, key string, req ExecRequest) (ExecutionReceipt, error) {
	if strings.TrimSpace(taskID) != taskID {
		return ExecutionReceipt{}, ErrBadRequest
	}
	if err := ValidateTaskID(taskID); err != nil {
		return ExecutionReceipt{}, err
	}
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		return ExecutionReceipt{}, ErrBadRequest
	}
	if err := ValidateExecRequest(&req); err != nil {
		return ExecutionReceipt{}, err
	}
	digest, err := ExecRequestDigest(req)
	if err != nil {
		return ExecutionReceipt{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.db.ExecContext(ctx, `INSERT INTO executions(id,task_id,action_key,request_digest,state,created_at,updated_at) VALUES(?,?,?,?,'reserved',?,?) ON CONFLICT(task_id,action_key) DO NOTHING`, uuid.NewString(), taskID, key, digest, now, now)
	if err != nil {
		return ExecutionReceipt{}, err
	}
	var id string
	if err = s.db.QueryRowContext(ctx, `SELECT id FROM executions WHERE task_id=? AND action_key=?`, taskID, key).Scan(&id); err != nil {
		return ExecutionReceipt{}, err
	}
	receipt, err := s.Get(ctx, taskID, id)
	if err == nil && receipt.RequestDigest != digest {
		err = ErrExecutionConflict
	}
	return receipt, err
}

func (s *ExecutionStore) Get(ctx context.Context, taskID, id string) (ExecutionReceipt, error) {
	var r ExecutionReceipt
	err := s.db.QueryRowContext(ctx, `SELECT id,task_id,action_key,request_digest,state,worker_id,proxy_id,backend_execution_id,response_digest,capture_exclusive,capture_sealed,created_at,updated_at FROM executions WHERE task_id=? AND id=?`, taskID, id).Scan(&r.ID, &r.TaskID, &r.ActionKey, &r.RequestDigest, &r.State, &r.WorkerID, &r.ProxyID, &r.BackendExecutionID, &r.ResponseDigest, &r.CaptureExclusive, &r.CaptureSealed, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return r, err
}

// Cancel proves non-execution only by winning the same persisted state fence
// that Start uses. Absence of a receipt or a worker is never such proof.
func (s *ExecutionStore) Cancel(ctx context.Context, taskID, id string) (ExecutionReceipt, error) {
	_, err := s.db.ExecContext(ctx, `UPDATE executions SET state='not_executed',updated_at=? WHERE task_id=? AND id=? AND state='reserved'`, time.Now().UTC().Format(time.RFC3339Nano), taskID, id)
	if err != nil {
		return ExecutionReceipt{}, err
	}
	r, err := s.Get(ctx, taskID, id)
	if err == nil && r.State != "not_executed" {
		err = ErrExecutionConflict
	}
	return r, err
}

// Execute commits uncertainty BEFORE entering the backend. Cancellation, backend
// error, and failed completion persistence all retain the started fence. A second
// caller (including another runner process) can never enter on the same ID.
func (s *ExecutionStore) Execute(ctx context.Context, taskID, id string, req ExecRequest, b Backend) (ExecResponse, error) {
	if err := ValidateExecRequest(&req); err != nil {
		return ExecResponse{}, err
	}
	digest, err := ExecRequestDigest(req)
	if err != nil {
		return ExecResponse{}, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET state='started',updated_at=? WHERE task_id=? AND id=? AND request_digest=? AND state='reserved'`, time.Now().UTC().Format(time.RFC3339Nano), taskID, id, digest)
	if err != nil {
		return ExecResponse{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return ExecResponse{}, err
	}
	if n != 1 {
		return ExecResponse{}, ErrExecutionConflict
	}
	if b == nil {
		return ExecResponse{}, errors.New("execution backend unavailable")
	}
	// A backend that can isolate the execution's egress runs it in an
	// execution-exclusive proxy session. Otherwise the command still runs, with
	// no capture session, and nothing downstream can treat its traffic as
	// execution-specific.
	var out ExecResponse
	if capturing, ok := b.(CaptureExecutor); ok {
		out, err = capturing.ExecCapture(ctx, taskID, id, req)
	} else {
		out, err = b.Exec(ctx, taskID, req)
	}
	if err != nil {
		return ExecResponse{}, err
	}
	var exclusive, sealed bool
	if session := out.CaptureSession; session != nil {
		if session.ExecutionID != id {
			out.CaptureSession = nil
		} else {
			exclusive, sealed = session.Exclusive, session.Sealed
		}
	}
	hash, err := ExecResponseDigest(out)
	if err != nil {
		return ExecResponse{}, err
	}
	// Persist even if the HTTP caller disappeared after completion. This bounded
	// operation does not authorize or restart work.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	res, err = s.db.ExecContext(saveCtx, `UPDATE executions SET state='completed',worker_id=?,proxy_id=?,backend_execution_id=?,response_digest=?,capture_exclusive=?,capture_sealed=?,updated_at=? WHERE task_id=? AND id=? AND state='started'`, out.WorkerID, out.ProxyID, out.BackendExecutionID, hash, exclusive, sealed, time.Now().UTC().Format(time.RFC3339Nano), taskID, id)
	if err != nil {
		return ExecResponse{}, fmt.Errorf("persist execution completion: %w", err)
	}
	n, err = res.RowsAffected()
	if err != nil {
		return ExecResponse{}, err
	}
	if n != 1 {
		return ExecResponse{}, ErrExecutionConflict
	}
	out.ExecutionID = id
	return out, nil
}
