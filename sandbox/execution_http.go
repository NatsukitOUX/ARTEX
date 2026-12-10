package sandbox

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
)

type ExecutionAdmission struct {
	ActionKey string      `json:"action_key"`
	Request   ExecRequest `json:"request"`
}

// NewDurableRunnerServer enables the separate, fenced execution API. The legacy
// API retains its semantics for ordinary API-key tasks. A guarded caller must
// use admission/start and never fall back to the legacy endpoint.
func NewDurableRunnerServer(token, version string, backend Backend, store *ExecutionStore) (*RunnerServer, error) {
	if store == nil {
		return nil, errors.New("durable execution store required")
	}
	rs, err := NewRunnerServer(token, version, backend)
	if err != nil {
		return nil, err
	}
	rs.executions = store
	return rs, nil
}

func decodeExecutionRequest(w http.ResponseWriter, r *http.Request, out any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		writeRunnerErr(w, 400, "invalid execution request")
		return false
	}
	var extra any
	if !errors.Is(d.Decode(&extra), io.EOF) {
		writeRunnerErr(w, 400, "invalid execution request")
		return false
	}
	return true
}

func (rs *RunnerServer) executionPath(w http.ResponseWriter, r *http.Request) bool {
	if rs.executions == nil {
		writeRunnerErr(w, 503, "durable execution unavailable")
		return false
	}
	if err := ValidateTaskID(r.PathValue("id")); err != nil {
		writeRunnerErr(w, 400, "invalid task")
		return false
	}
	if id := r.PathValue("execution"); id != "" {
		if _, err := uuid.Parse(id); err != nil {
			writeRunnerErr(w, 400, "invalid execution")
			return false
		}
	}
	return true
}
func (rs *RunnerServer) handleReserveExecution(w http.ResponseWriter, r *http.Request) {
	if !rs.executionPath(w, r) {
		return
	}
	var in ExecutionAdmission
	if !decodeExecutionRequest(w, r, &in) {
		return
	}
	out, err := rs.executions.Reserve(r.Context(), r.PathValue("id"), in.ActionKey, in.Request)
	if err != nil {
		rs.writeBackendErr(w, err)
		return
	}
	writeRunnerJSON(w, 200, out)
}
func (rs *RunnerServer) handleGetExecution(w http.ResponseWriter, r *http.Request) {
	if !rs.executionPath(w, r) {
		return
	}
	out, err := rs.executions.Get(r.Context(), r.PathValue("id"), r.PathValue("execution"))
	if err != nil {
		rs.writeBackendErr(w, err)
		return
	}
	writeRunnerJSON(w, 200, out)
}
func (rs *RunnerServer) handleCancelExecution(w http.ResponseWriter, r *http.Request) {
	if !rs.executionPath(w, r) {
		return
	}
	out, err := rs.executions.Cancel(r.Context(), r.PathValue("id"), r.PathValue("execution"))
	if err != nil {
		rs.writeBackendErr(w, err)
		return
	}
	writeRunnerJSON(w, 200, out)
}
func (rs *RunnerServer) handleStartExecution(w http.ResponseWriter, r *http.Request) {
	if !rs.executionPath(w, r) {
		return
	}
	var in ExecRequest
	if !decodeExecutionRequest(w, r, &in) {
		return
	}
	out, err := rs.executions.Execute(r.Context(), r.PathValue("id"), r.PathValue("execution"), in, rs.backend)
	if err != nil {
		rs.writeBackendErr(w, err)
		return
	}
	writeRunnerJSON(w, 200, out)
}
