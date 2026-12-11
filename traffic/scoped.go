package traffic

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Autumn-27/artex/capture"
	"github.com/Autumn-27/artex/db"
)

const MaxCaptureBody = capture.MaxBody

type ScopedExchange = capture.Exchange

// ScopedOwner is issued by the private ingress. No worker-supplied field sets it.
type ScopedOwner struct {
	TaskID   string
	Complete bool
	Reason   string
	// ExecutionID is the runner execution whose exclusive proxy session
	// delivered the exchange; empty for a task-shared proxy. Digest is the
	// SHA-256 of the delivered exchange.
	ExecutionID string
	Digest      string
}

// ScopedLease is the identity the authenticated runner resolved a proxy ingest
// capability to. Nothing in a delivered exchange can set either field.
type ScopedLease struct {
	TaskID      string
	ExecutionID string
}

func (t *Traffic) ScopedOwner(ctx context.Context, id string) (ScopedOwner, bool, error) {
	var o ScopedOwner
	var complete int
	err := t.db.QueryRowContext(ctx, `SELECT task_id,complete,reason,execution_id,digest FROM scoped_exchange_owners WHERE exchange_id=?`, id).Scan(&o.TaskID, &complete, &o.Reason, &o.ExecutionID, &o.Digest)
	if errors.Is(err, sql.ErrNoRows) {
		return o, false, nil
	}
	if err != nil {
		return o, false, err
	}
	o.Complete = complete == 1
	return o, true, nil
}

func validScopedHeaders(h http.Header) error {
	for k, vals := range h {
		if !validHeaderName(k) {
			return fmt.Errorf("invalid header name")
		}
		for _, v := range vals {
			if strings.ContainsAny(v, "\r\n\x00") {
				return fmt.Errorf("invalid header value")
			}
		}
	}
	return nil
}

// RecordScoped is called only after the ingress authenticates the current
// proxy lease. It never dials the URL. A duplicate id is accepted only when
// both its verified owner and every captured byte are identical.
func (t *Traffic) RecordScoped(ctx context.Context, taskID string, e ScopedExchange) (bool, error) {
	replayed, _, err := t.RecordScopedLease(ctx, ScopedLease{TaskID: taskID}, e)
	return replayed, err
}

// RecordScopedLease stores the exchange with the task and, for an
// execution-exclusive proxy session, the execution the runner resolved. The
// owner row is written once in the exchange's transaction and never updated; a
// redelivery must match task, execution and bytes. It returns the digest stored
// in the owner row.
func (t *Traffic) RecordScopedLease(ctx context.Context, lease ScopedLease, e ScopedExchange) (bool, string, error) {
	if len(lease.ExecutionID) > 64 {
		return false, "", errors.New("invalid execution ID")
	}
	return t.recordScopedOwned(ctx, lease.TaskID, lease.ExecutionID, e)
}

func (t *Traffic) recordScopedOwned(ctx context.Context, taskID, executionID string, e ScopedExchange) (replayedOut bool, digestOut string, errOut error) {
	replayed, err := func() (bool, error) {
		if t == nil {
			return false, errors.New("traffic store unavailable")
		}
		if taskID == "" || len(taskID) > 64 {
			return false, errors.New("invalid task ID")
		}
		if !strings.HasPrefix(e.ID, "scoped-") || len(e.ID) != len("scoped-")+32 {
			return false, errors.New("invalid scoped exchange id")
		}
		if _, err := hex.DecodeString(strings.TrimPrefix(e.ID, "scoped-")); err != nil {
			return false, errors.New("invalid scoped exchange id")
		}
		u, err := url.Parse(e.URL)
		if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.ForceQuery || !capture.QueryAdmitted(u.RawQuery) || u.Fragment != "" || u.Opaque != "" {
			return false, errors.New("invalid scoped URL")
		}
		if !validHeaderName(e.Method) || e.Status < 0 || e.Status > 599 {
			return false, errors.New("invalid scoped HTTP status or method")
		}
		if len(e.RequestBody) > MaxCaptureBody || len(e.ResponseBody) > MaxCaptureBody {
			return false, errors.New("capture body too large")
		}
		// A request body is stored only with a complete exchange and only
		// when it passes the same credential screen the proxy applied.
		if len(e.RequestBody) != 0 && (!e.Complete || !capture.BodyAdmitted(e.RequestHeaders.Get("Content-Type"), e.RequestBody)) {
			return false, errors.New("request body is not admitted to scoped evidence")
		}
		if !e.Complete && u.RawQuery != "" {
			return false, errors.New("an incomplete capture carries no query string")
		}
		if err := validScopedHeaders(e.RequestHeaders); err != nil {
			return false, err
		}
		if err := validScopedHeaders(e.ResponseHeaders); err != nil {
			return false, err
		}
		if e.Complete && (e.Status < 100 || e.Reason != "") {
			return false, errors.New("invalid complete capture")
		}
		if !e.Complete && e.Reason == "" {
			return false, errors.New("incomplete capture requires reason")
		}
		for _, h := range []http.Header{e.RequestHeaders, e.ResponseHeaders} {
			for k := range h {
				if !capture.SafeHeaderName(k) {
					return false, errors.New("unsafe header in capture")
				}
			}
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return false, err
		}
		digest := sha256.Sum256(raw)
		digestHex := hex.EncodeToString(digest[:])
		digestOut = digestHex
		t.wmu.Lock()
		defer t.wmu.Unlock()
		var priorTask, priorDigest, priorExecution string
		err = t.db.QueryRowContext(ctx, `SELECT task_id,digest,execution_id FROM scoped_exchange_owners WHERE exchange_id=?`, e.ID).Scan(&priorTask, &priorDigest, &priorExecution)
		if err == nil {
			if priorTask == taskID && priorDigest == digestHex && priorExecution == executionID {
				return true, nil
			}
			return false, errors.New("exchange ID replay with different owner or content")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		var exists int
		err = t.db.QueryRowContext(ctx, `SELECT 1 FROM exchanges WHERE id=?`, e.ID).Scan(&exists)
		if err == nil {
			return false, errors.New("exchange ID already exists")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		reqB := t.spill(e.RequestBody, e.RequestHeaders.Get("Content-Type"))
		respB := t.spill(e.ResponseBody, e.ResponseHeaders.Get("Content-Type"))
		tx, err := t.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback() //nolint:errcheck
		now := time.Now().Unix()
		res, err := tx.ExecContext(ctx, `INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path) VALUES(?,?,?,?,?,?,?,?,?,?,'')`,
			e.ID, now, u.Hostname(), e.Method, db.TemplatePath(u.EscapedPath()), e.URL, e.Status, e.ResponseHeaders.Get("Content-Type"), len(e.RequestBody), len(e.ResponseBody))
		if err != nil {
			return false, err
		}
		rowID, err := res.LastInsertId()
		if err != nil {
			return false, err
		}
		reqHead := fmt.Sprintf("%s %s HTTP/1.1\n%s", e.Method, u.RequestURI(), headerLines(e.RequestHeaders))
		respHead := fmt.Sprintf("HTTP %d\n%s", e.Status, headerLines(e.ResponseHeaders))
		_, err = tx.ExecContext(ctx, `INSERT INTO exchange_bodies(id,req_head,req_body,req_blob,resp_head,resp_body,resp_blob) VALUES(?,?,?,?,?,?,?)`,
			e.ID, reqHead, reqB.inline, nullIfEmpty(reqB.hash), respHead, respB.inline, nullIfEmpty(respB.hash))
		if err != nil {
			return false, err
		}
		if t.fts {
			idx := strings.Join([]string{e.URL, reqHead, string(e.RequestBody), respHead, string(e.ResponseBody)}, "\n")
			if _, err := tx.ExecContext(ctx, `INSERT INTO ex_fts(rowid,content) VALUES(?,?)`, rowID, idx); err != nil {
				return false, err
			}
		}
		for _, hash := range []string{reqB.hash, respB.hash} {
			if hash != "" {
				if _, err = tx.ExecContext(ctx, `INSERT INTO blob_refs(hash,exchange_id) VALUES(?,?)`, hash, e.ID); err != nil {
					return false, err
				}
			}
		}
		complete := 0
		if e.Complete {
			complete = 1
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO scoped_exchange_owners(exchange_id,task_id,digest,complete,reason,execution_id) VALUES(?,?,?,?,?,?)`, e.ID, taskID, digestHex, complete, e.Reason, executionID)
		if err != nil {
			return false, err
		}
		if err = tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}()
	return replayed, digestOut, err
}
