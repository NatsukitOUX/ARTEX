package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/chatgptplan"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/google/uuid"
)

// planOpBackend completes any command without running anything.
type planOpBackend struct{}

func (planOpBackend) Ping(context.Context) error           { return nil }
func (planOpBackend) Recover(context.Context) (int, error) { return 0, nil }
func (planOpBackend) WorkerCount() int                     { return 0 }
func (planOpBackend) Kill(context.Context, string) error   { return nil }
func (planOpBackend) Delete(context.Context, string) error { return nil }
func (planOpBackend) Exec(context.Context, string, sandbox.ExecRequest) (sandbox.ExecResponse, error) {
	return sandbox.ExecResponse{Stdout: "ok"}, nil
}

type planOpFixture struct {
	t      *testing.T
	s      *Server
	m      *Manager
	ledger *sandbox.ExecutionStore
	token  string
}

// planOpTask is one guarded task stopped with an action of the given runner
// receipt state behind an uncertain tool call.
type planOpTask struct {
	f        *planOpFixture
	task     *Task
	id       int64
	run      uuid.UUID
	intent   int64
	response int64
	exec     string
}

var planOpRequest = sandbox.ExecRequest{Argv: []string{"true"}}

func newPlanOpFixture(t *testing.T) *planOpFixture {
	t.Helper()
	skipWithoutDSN(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	ledger, err := sandbox.OpenExecutionStore(filepath.Join(t.TempDir(), "runner.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	runner, err := sandbox.NewDurableRunnerServer("synthetic-runner-token", "test", nil, ledger)
	if err != nil {
		t.Fatal(err)
	}
	runnerHTTP := httptest.NewServer(runner.Handler())
	t.Cleanup(runnerHTTP.Close)
	previous := agent.CurrentSandboxExecutor()
	t.Cleanup(func() { agent.SetSandboxExecutor(previous) })
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir(), WithSandbox(sandbox.NewClient(runnerHTTP.URL, "synthetic-runner-token"), sandbox.ModeRequired))
	t.Cleanup(func() { stopTestServer(t, s, cancel) })
	s.applyPasswordVersion(1)
	token, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	return &planOpFixture{t: t, s: s, m: m, ledger: ledger, token: token}
}

func (f *planOpFixture) do(method, path, body, bearer string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, r)
	return w
}

// uncertain builds a held task owned by owner. receipt is the state the runner
// reports for the admitted execution: started, completed, reserved or
// not_executed.
func (f *planOpFixture) uncertain(owner, receipt string) *planOpTask {
	t := f.t
	t.Helper()
	ctx := t.Context()
	pg := f.m.pg
	cred := &db.ChatGPTPlanCredential{OwnerSubject: owner, ClientID: "oaiapp_p17f_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture-" + uuid.NewString(), Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID) })
	profile := &db.ChatGPTPlanModelProfile{Name: "p17f-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture"}
	if err := pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	task, err := f.m.CreateTaskWithOptions("p17f operator recovery", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	o := &planOpTask{f: f, task: task, run: uuid.New()}
	o.id, _ = strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() { pg.Exec(`DELETE FROM tasks WHERE id=$1`, o.id) })
	if err := pg.AuthorizeChatGPTPlanRun(ctx, o.run, owner, 1, profile.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := pg.BindChatGPTPlanRunToTask(ctx, o.run, o.id, owner, 1); err != nil {
		t.Fatal(err)
	}
	if o.intent, err = task.Store.AddIntent(map[string]any{"summary": "synthetic GET"}, 1, nil, "fixture"); err != nil {
		t.Fatal(err)
	}
	if token, err := task.Store.ClaimIntentToken(o.intent, "worker"); err != nil || token == "" {
		t.Fatalf("claim: %q %v", token, err)
	}
	session := agent.WorkerSessionID(task.ExpID, o.intent)
	const input = `{"url":"http://192.0.2.1/"}`
	msg := []byte(`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"fixture_http_get","input":` + input + `}]}`)
	if o.response, err = pg.StoreChatGPTPlanModelResponse(ctx, o.id, session, uuid.New(), msg, "tool_use", []db.ChatGPTPlanToolCall{{ToolUseID: "call_1", ToolName: "fixture_http_get", Input: input}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.BeginChatGPTPlanToolCall(ctx, o.id, session, "call_1", "fixture_http_get", []byte(input), o.intent); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.MarkChatGPTPlanSandboxDispatchForCall(ctx, o.id, o.id, task.ExpID, o.intent, session, "call_1"); err != nil {
		t.Fatal(err)
	}
	reserved, err := f.ledger.Reserve(ctx, task.ID, planActionKey(o.intent), planOpRequest)
	if err != nil {
		t.Fatal(err)
	}
	o.exec = reserved.ID
	if err := pg.BindChatGPTPlanRunnerAdmission(ctx, o.id, o.intent, reserved.ID, reserved.RequestDigest, 1); err != nil {
		t.Fatal(err)
	}
	switch receipt {
	case "started":
		// Entered the backend and recorded no completion.
		if _, err := f.ledger.Execute(ctx, task.ID, o.exec, planOpRequest, nil); err == nil {
			t.Fatal("execution without a backend completed")
		}
	case "completed":
		if _, err := f.ledger.Execute(ctx, task.ID, o.exec, planOpRequest, planOpBackend{}); err != nil {
			t.Fatal(err)
		}
	case "not_executed":
		if _, err := f.ledger.Cancel(ctx, task.ID, o.exec); err != nil {
			t.Fatal(err)
		}
	case "reserved":
	default:
		t.Fatalf("receipt state %q", receipt)
	}
	if got, err := f.ledger.Get(ctx, task.ID, o.exec); err != nil || got.State != receipt {
		t.Fatalf("runner receipt %+v %v, want %s", got, err, receipt)
	}
	if err := pg.MarkChatGPTPlanToolCallUncertain(ctx, o.id, session, "call_1", "the runner started the execution and recorded no completion"); err != nil {
		t.Fatal(err)
	}
	if err := pg.HoldChatGPTPlanTask(ctx, o.id); err != nil {
		t.Fatal(err)
	}
	f.s.engine.Pause(task.ID, agent.AbortPausedOnReload)
	if err := f.m.SetTaskPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	return o
}

func (o *planOpTask) path(suffix string) string {
	return fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery%s", o.id, suffix)
}

func (o *planOpTask) view() planRecoveryView {
	o.f.t.Helper()
	w := o.f.do("GET", o.path(""), "", o.f.token)
	if w.Code != 200 {
		o.f.t.Fatalf("recovery view: %d %s", w.Code, w.Body.String())
	}
	var v planRecoveryView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		o.f.t.Fatal(err)
	}
	return v
}

// original returns the uncertain call of the fixture as the view shows it.
func (o *planOpTask) original() planRecoveryCallView {
	o.f.t.Helper()
	for _, c := range o.view().Calls {
		if c.ResponseID == o.response && c.ToolUseID == "call_1" {
			return c
		}
	}
	o.f.t.Fatal("the uncertain call is not in the recovery view")
	return planRecoveryCallView{}
}

func (o *planOpTask) retryBody(digest string, ack, consent bool) string {
	return fmt.Sprintf(`{"decision":"retry","response_id":%d,"tool_use_id":"call_1","justification":"target log shows no request","acknowledge_duplicate_effect":%v,"consent":%v,"review_digest":%q}`, o.response, ack, consent, digest)
}

func (o *planOpTask) count(query string, args ...any) int {
	o.f.t.Helper()
	var n int
	if err := o.f.m.pg.QueryRowContext(o.f.t.Context(), query, append([]any{o.id}, args...)...).Scan(&n); err != nil {
		o.f.t.Fatal(err)
	}
	return n
}

// untouched checks that nothing was created, released or run for the task.
func (o *planOpTask) untouched(why string) {
	o.f.t.Helper()
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_retry_attempts WHERE task_id=$1`); n != 0 {
		o.f.t.Fatalf("%s: %d retry attempt(s) created", why, n)
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_recovery_holds WHERE task_id=$1`); n != 1 {
		o.f.t.Fatalf("%s: hold released", why)
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`); n != 1 {
		o.f.t.Fatalf("%s: %d admissions", why, n)
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_tool_calls WHERE task_id=$1 AND state='uncertain'`); n != 1 {
		o.f.t.Fatalf("%s: the uncertain call changed", why)
	}
	if snap := o.task.lifecycleSnapshot(); !snap.Paused || !o.f.s.engine.IsPaused(o.task.ID) {
		o.f.t.Fatalf("%s: task no longer paused", why)
	}
}

func TestPlanOperatorRoutesRequireTheOwnerAndACurrentSession(t *testing.T) {
	f := newPlanOpFixture(t)
	mine := f.uncertain("ARTEX", "started")
	theirs := f.uncertain("someone-else", "started")
	digest := mine.original().Retry.ReviewDigest
	if digest == "" {
		t.Fatal("an eligible action has no review digest")
	}
	stale, err := signJWTVersion(f.s.jwtKey, 7)
	if err != nil {
		t.Fatal(err)
	}
	resume := `{"decision":"resume","justification":"checked"}`
	for _, o := range []*planOpTask{mine, theirs} {
		for name, bearer := range map[string]string{"no session": "", "forged session": "not-a-token", "session of another password version": stale} {
			for _, req := range [][3]string{{"GET", "", ""}, {"POST", "/resume", resume}, {"POST", "/retry", o.retryBody(digest, true, true)}} {
				if w := f.do(req[0], o.path(req[1]), req[2], bearer); w.Code != 401 {
					t.Fatalf("%s %s%s: %d %s", name, req[0], req[1], w.Code, w.Body.String())
				}
			}
		}
	}
	// A valid session of another account, and tasks that do not exist.
	for _, req := range [][3]string{{"GET", "", ""}, {"POST", "/resume", resume}, {"POST", "/retry", theirs.retryBody(digest, true, true)}} {
		if w := f.do(req[0], theirs.path(req[1]), req[2], f.token); w.Code != 403 {
			t.Fatalf("task of another owner %s%s: %d %s", req[0], req[1], w.Code, w.Body.String())
		}
		missing := fmt.Sprintf("/api/chatgpt-plan/tasks/%d/recovery%s", theirs.id+1000000, req[1])
		if w := f.do(req[0], missing, req[2], f.token); w.Code != 403 {
			t.Fatalf("unknown task %s%s: %d", req[0], req[1], w.Code)
		}
	}
	// An ordinary, unguarded task has no recovery view either.
	plain, err := f.m.CreateTaskWithOptions("plain", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, plain.ID) })
	if w := f.do("GET", "/api/chatgpt-plan/tasks/"+plain.ID+"/recovery", "", f.token); w.Code != 403 {
		t.Fatalf("unguarded task: %d", w.Code)
	}
	// A decision that is not explicit is not a decision.
	for _, body := range []string{
		`{"decision":"retry","justification":"x"}`, `{"decision":"resume","justification":" "}`, `{"decision":"resume"}`,
		`{"justification":"x"}`, `{"decision":"resume","justification":"x","actor":"other"}`, `not json`,
	} {
		if w := f.do("POST", mine.path("/resume"), body, f.token); w.Code != 400 {
			t.Fatalf("resume body %s: %d", body, w.Code)
		}
	}
	for _, body := range []string{
		`{"decision":"resume","response_id":1,"tool_use_id":"call_1","justification":"x","acknowledge_duplicate_effect":true,"consent":true,"review_digest":"x"}`,
		`{"decision":"retry","tool_use_id":"call_1","justification":"x","acknowledge_duplicate_effect":true,"consent":true,"review_digest":"x"}`,
		`{"decision":"retry","response_id":1,"tool_use_id":"call_1","justification":"","acknowledge_duplicate_effect":true,"consent":true,"review_digest":"x"}`,
		`{"decision":"retry","response_id":1,"tool_use_id":"call_1","justification":"x","acknowledge_duplicate_effect":true,"consent":true,"review_digest":"x","session_version":1}`,
	} {
		if w := f.do("POST", mine.path("/retry"), body, f.token); w.Code != 400 {
			t.Fatalf("retry body %s: %d", body, w.Code)
		}
	}
	mine.untouched("refused requests")
	theirs.untouched("requests of another account")
	for _, o := range []*planOpTask{mine, theirs} {
		if n := o.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1`); n != 0 {
			t.Fatalf("%d operator decisions recorded for requests that were not decisions", n)
		}
	}
	// The login session changes (password change): the old token is refused,
	// and the new session cannot act on consent given under the old one.
	f.s.applyPasswordVersion(2)
	if w := f.do("POST", mine.path("/retry"), mine.retryBody(digest, true, true), f.token); w.Code != 401 {
		t.Fatalf("old session after a password change: %d", w.Code)
	}
	fresh, err := signJWTVersion(f.s.jwtKey, 2)
	if err != nil {
		t.Fatal(err)
	}
	f.token = fresh
	if c := mine.original(); c.Retry.Eligible || c.Decision != "blocked" {
		t.Fatalf("retry offered to a login session the consent does not belong to: %+v", c.Retry)
	}
	if w := f.do("POST", mine.path("/retry"), mine.retryBody(digest, true, true), fresh); w.Code != 409 {
		t.Fatalf("retry under another login session: %d %s", w.Code, w.Body.String())
	}
	if w := f.do("POST", mine.path("/resume"), resume, fresh); w.Code != 409 {
		t.Fatalf("resume under another login session: %d %s", w.Code, w.Body.String())
	}
	mine.untouched("another login session")
	if n := mine.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND outcome='blocked' AND session_version=2`); n != 2 {
		t.Fatalf("%d blocked decisions recorded", n)
	}
}

func TestPlanOperatorRetryDefaultsToBlocked(t *testing.T) {
	f := newPlanOpFixture(t)
	resume := `{"decision":"resume","justification":"checked the target"}`

	// The outcome is displayed before a decision, and classified.
	started := f.uncertain("ARTEX", "started")
	v := started.view()
	c := started.original()
	if !v.Held || !v.Paused || v.ResumeAvailable || len(v.ResumeBlocked) == 0 || c.Class != PlanActionUncertain || c.Decision != "retry_decision" ||
		c.Receipt == nil || c.Receipt.State != "started" || c.Receipt.ID != started.exec || c.Evidence == nil || !c.Retry.Eligible || len(c.Retry.ReviewDigest) != 64 ||
		c.Input != `{"url":"http://192.0.2.1/"}` || c.Reason == "" {
		t.Fatalf("recovery view of an uncertain action: %+v call=%+v retry=%+v", v, c, c.Retry)
	}

	// Resume is not a way to run an uncertain action, by either route.
	if w := f.do("POST", started.path("/resume"), resume, f.token); w.Code != 409 || !strings.Contains(w.Body.String(), `"outcome":"blocked"`) {
		t.Fatalf("resume over an uncertain action: %d %s", w.Code, w.Body.String())
	}
	for _, action := range []string{"resume", "resume_planning"} {
		if w := f.do("POST", "/api/tasks/"+started.task.ID+"/control", `{"action":"`+action+`"}`, f.token); w.Code != 409 {
			t.Fatalf("ordinary %s of a held guarded task: %d %s", action, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{fmt.Sprintf("/api/tasks/%s/intents/%d/rerun", started.task.ID, started.intent), "/api/tasks/" + started.task.ID + "/intents/rerun-blocked"} {
		if w := f.do("POST", path, `{}`, f.token); w.Code/100 == 2 && strings.Contains(w.Body.String(), `"reopened":`) && !strings.Contains(w.Body.String(), `"reopened":0`) {
			t.Fatalf("ordinary intent rerun reopened a dispatched intent: %s %s", path, w.Body.String())
		}
	}
	started.untouched("resume attempts")

	// Missing acknowledgement, consent or review.
	digest := c.Retry.ReviewDigest
	for name, body := range map[string]string{
		"no acknowledgement": started.retryBody(digest, false, true),
		"no consent":         started.retryBody(digest, true, false),
		"outcome not shown":  started.retryBody("", true, true),
		"another outcome":    started.retryBody(strings.Repeat("0", 64), true, true),
	} {
		if w := f.do("POST", started.path("/retry"), body, f.token); w.Code != 409 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	started.untouched("incomplete retry decisions")

	// Contradictory records.
	for state, want := range map[string]string{"completed": "known to have run", "reserved": "contradicts"} {
		o := f.uncertain("ARTEX", state)
		call := o.original()
		if call.Retry.Eligible || call.Decision != "blocked" || call.Retry.ReviewDigest != "" || !strings.Contains(strings.Join(call.Retry.Blocked, " "), want) {
			t.Fatalf("receipt %s: retry offered: %+v", state, call.Retry)
		}
		// Even with the digest of an eligible action and every flag set.
		if w := f.do("POST", o.path("/retry"), o.retryBody(digest, true, true), f.token); w.Code != 409 {
			t.Fatalf("receipt %s: %d %s", state, w.Code, w.Body.String())
		}
		o.untouched("receipt " + state)
	}
	// The runner has no such execution: the receipt was lost.
	lost := f.uncertain("ARTEX", "started")
	if _, err := f.m.pg.Exec(`ALTER TABLE chatgpt_plan_runner_admissions DISABLE TRIGGER plan_runner_admission_no_update`); err != nil {
		t.Fatal(err)
	}
	_, err := f.m.pg.Exec(`UPDATE chatgpt_plan_runner_admissions SET execution_id=$2 WHERE task_id=$1`, lost.id, uuid.New())
	if _, eerr := f.m.pg.Exec(`ALTER TABLE chatgpt_plan_runner_admissions ENABLE TRIGGER plan_runner_admission_no_update`); eerr != nil || err != nil {
		t.Fatal(err, eerr)
	}
	if call := lost.original(); call.Retry.Eligible || !strings.Contains(strings.Join(call.Retry.Blocked, " "), "no receipt") {
		t.Fatalf("missing receipt: retry offered: %+v", call.Retry)
	}
	if w := f.do("POST", lost.path("/retry"), lost.retryBody(digest, true, true), f.token); w.Code != 409 {
		t.Fatalf("missing receipt: %d", w.Code)
	}
	lost.untouched("missing receipt")

	// An operator assessment that the action completed.
	assessed := f.uncertain("ARTEX", "started")
	own := assessed.original().Retry.ReviewDigest
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/actions/%d/assessment", assessed.id, assessed.intent), `{"outcome":"confirmed_completed","justification":"target log shows the request"}`, f.token); w.Code != 201 {
		t.Fatalf("assessment: %d %s", w.Code, w.Body.String())
	}
	if w := f.do("POST", assessed.path("/retry"), assessed.retryBody(own, true, true), f.token); w.Code != 409 {
		t.Fatalf("retry of an action assessed as completed: %d %s", w.Code, w.Body.String())
	}
	assessed.untouched("contradicting assessment")

	// The evidence changes between display and decision.
	changed := f.uncertain("ARTEX", "started")
	shown := changed.original().Retry.ReviewDigest
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/tasks/%d/actions/%d/assessment", changed.id, changed.intent), `{"outcome":"uncertain","justification":"nothing in the target log"}`, f.token); w.Code != 201 {
		t.Fatalf("assessment: %d %s", w.Code, w.Body.String())
	}
	if w := f.do("POST", changed.path("/retry"), changed.retryBody(shown, true, true), f.token); w.Code != 409 || !strings.Contains(w.Body.String(), "not what was reviewed") {
		t.Fatalf("decision on a stale view: %d %s", w.Code, w.Body.String())
	}
	changed.untouched("stale view")
	if now := changed.original().Retry.ReviewDigest; now == shown || now == "" {
		t.Fatalf("review digest did not follow the evidence: %s", now)
	}

	// Cross-task: an action named under another task, both owned by the caller.
	other := f.uncertain("ARTEX", "started")
	body := fmt.Sprintf(`{"decision":"retry","response_id":%d,"tool_use_id":"call_1","justification":"x","acknowledge_duplicate_effect":true,"consent":true,"review_digest":%q}`, other.response, other.original().Retry.ReviewDigest)
	if w := f.do("POST", started.path("/retry"), body, f.token); w.Code != 409 || !strings.Contains(w.Body.String(), "no such uncertain action") {
		t.Fatalf("action of another task: %d %s", w.Code, w.Body.String())
	}
	started.untouched("cross-task")
	other.untouched("cross-task")

	// Revoked consent.
	revoked := f.uncertain("ARTEX", "started")
	before := revoked.original().Retry.ReviewDigest
	if err := f.m.pg.RevokeChatGPTPlanRun(t.Context(), revoked.run, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	if call := revoked.original(); call.Retry.Eligible {
		t.Fatalf("retry offered after consent was revoked: %+v", call.Retry)
	}
	if w := f.do("POST", revoked.path("/retry"), revoked.retryBody(before, true, true), f.token); w.Code != 409 || !strings.Contains(w.Body.String(), "consent") {
		t.Fatalf("retry after consent was revoked: %d %s", w.Code, w.Body.String())
	}
	if w := f.do("POST", revoked.path("/resume"), resume, f.token); w.Code != 409 {
		t.Fatalf("resume after consent was revoked: %d %s", w.Code, w.Body.String())
	}
	revoked.untouched("revoked consent")

	// A task that is running cannot have an action retried.
	running := f.uncertain("ARTEX", "started")
	live := running.original().Retry.ReviewDigest
	f.s.engine.paused.Store(running.task.ID, false)
	if w := f.do("POST", running.path("/retry"), running.retryBody(live, true, true), f.token); w.Code != 409 || !strings.Contains(w.Body.String(), "not stopped") {
		t.Fatalf("retry on a task that is not stopped: %d %s", w.Code, w.Body.String())
	}
	f.s.engine.paused.Store(running.task.ID, true)
	running.untouched("running task")

	// Every refused decision above left an audit row and nothing else.
	if n := started.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND actor_subject='ARTEX' AND outcome IN ('blocked','refused')`); n < 6 {
		t.Fatalf("%d refused decisions recorded for the first task", n)
	}
	if n := started.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND outcome='accepted'`); n != 0 {
		t.Fatalf("%d accepted decisions", n)
	}
}

func TestPlanOperatorRetryCreatesOneAttemptAndResumeIsSeparate(t *testing.T) {
	f := newPlanOpFixture(t)
	o := f.uncertain("ARTEX", "started")
	ctx := t.Context()
	digest := o.original().Retry.ReviewDigest

	// Repeated clicks and concurrent operator sessions: one attempt.
	const clicks = 12
	var wg sync.WaitGroup
	codes := make([]int, clicks)
	bodies := make([]string, clicks)
	for n := range clicks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := f.do("POST", o.path("/retry"), o.retryBody(digest, true, true), f.token)
			codes[n], bodies[n] = w.Code, w.Body.String()
		}()
	}
	wg.Wait()
	created := 0
	for n, code := range codes {
		switch code {
		case 201:
			created++
		case 409:
		default:
			t.Fatalf("concurrent retry decision %d: %d %s", n, code, bodies[n])
		}
	}
	if created != 1 || o.count(`SELECT count(*) FROM chatgpt_plan_retry_attempts WHERE task_id=$1`) != 1 {
		t.Fatalf("%d decisions accepted: %v", created, codes)
	}
	attempts, err := f.m.pg.ChatGPTPlanRetryAttempts(ctx, o.id)
	if err != nil || len(attempts) != 1 {
		t.Fatal(err)
	}
	a := attempts[0]
	if w := f.do("POST", o.path("/retry"), o.retryBody(digest, true, true), f.token); w.Code != 409 || !strings.Contains(w.Body.String(), fmt.Sprintf("retry attempt %d already exists", a.ID)) {
		t.Fatalf("click after the decision: %d %s", w.Code, w.Body.String())
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND decision='retry' AND outcome='accepted'`); n != 1 {
		t.Fatalf("%d accepted retry decisions", n)
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND decision='retry' AND outcome='refused'`); n != clicks {
		t.Fatalf("%d refused repeat decisions, want %d", n, clicks)
	}

	// The decision ran nothing and released nothing; the original execution
	// is as the runner left it and cannot be started.
	if a.Actor != "ARTEX" || a.SessionVersion != 1 || a.Justification != "target log shows no request" || a.ReviewedDigest != digest ||
		a.OriginalExecutionID != o.exec || a.OriginalIntentID != o.intent || a.RetryIntentID == o.intent || a.ExecutionID != "" {
		t.Fatalf("attempt: %+v", a)
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_recovery_holds WHERE task_id=$1`); n != 1 {
		t.Fatal("retry decision released the hold")
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`); n != 1 {
		t.Fatalf("%d admissions after the decision", n)
	}
	if receipt, err := f.ledger.Get(ctx, o.task.ID, o.exec); err != nil || receipt.State != "started" {
		t.Fatalf("original receipt: %+v %v", receipt, err)
	}
	if _, err := f.ledger.Execute(ctx, o.task.ID, o.exec, planOpRequest, planOpBackend{}); err == nil {
		t.Fatal("the original execution was started again")
	}
	if _, err := f.ledger.Cancel(ctx, o.task.ID, o.exec); err == nil {
		t.Fatal("the original execution was relabelled as not executed")
	}
	if receipt, err := f.ledger.Get(ctx, o.task.ID, o.exec); err != nil || receipt.State != "started" {
		t.Fatalf("original receipt after replay attempts: %+v %v", receipt, err)
	}

	// The view now tells the two apart: the original is superseded, the
	// re-issued call has not started and may be resumed.
	v := o.view()
	var original, reissued *planRecoveryCallView
	for n := range v.Calls {
		switch {
		case v.Calls[n].ResponseID == o.response:
			original = &v.Calls[n]
		case v.Calls[n].RetryOfAttempt == a.ID:
			reissued = &v.Calls[n]
		}
	}
	if original == nil || reissued == nil || original.CallState != db.PlanCallUncertain || original.Class != PlanActionSuperseded || original.Decision != "superseded" ||
		original.Retry == nil || original.Retry.Attempt == nil || original.Retry.Eligible || original.ResponseState != "closed" ||
		reissued.CallState != db.PlanCallReceived || reissued.Class != PlanActionNotStarted || reissued.Decision != "safe_resume" || reissued.ToolUseID != a.RetryToolUseID ||
		reissued.Input != original.Input || reissued.ExecutionID != "" || len(v.Attempts) != 1 {
		t.Fatalf("view after the retry decision: %+v", v)
	}
	// Ordinary task control is still not a way in.
	if w := f.do("POST", "/api/tasks/"+o.task.ID+"/control", `{"action":"resume"}`, f.token); w.Code != 409 {
		t.Fatalf("ordinary resume after a retry decision: %d %s", w.Code, w.Body.String())
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_recovery_holds WHERE task_id=$1`); n != 1 {
		t.Fatal("ordinary resume released the hold")
	}

	// Without the guarded provider in this process there is nothing that may
	// continue the task: resume is refused and the hold stays.
	if v.ResumeAvailable {
		t.Fatalf("resume offered without a guarded provider: %+v", v.ResumeBlocked)
	}
	if w := f.do("POST", o.path("/resume"), `{"decision":"resume","justification":"no provider here"}`, f.token); w.Code != 409 || !strings.Contains(w.Body.String(), "no guarded Plan provider") {
		t.Fatalf("resume without a guarded provider: %d %s", w.Code, w.Body.String())
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_recovery_holds WHERE task_id=$1`); n != 1 {
		t.Fatal("resume without a provider released the hold")
	}
	f.s.planClient = &chatgptplan.Client{Endpoints: chatgptplan.Endpoints{Issuer: "https://auth.example"}}
	authReq := httptest.NewRequest("POST", "http://artex.local/p17f", nil)
	authReq.Header.Set("Authorization", "Bearer "+f.token)
	if _, err := f.s.guardedLocalPlanProviderForTaskFixture(authReq, o.run, o.id, "http://127.0.0.1:1/v1/responses", true); err != nil {
		t.Fatal(err)
	}
	if v = o.view(); !v.ResumeAvailable {
		t.Fatalf("resume not offered: %+v", v.ResumeBlocked)
	}

	// The resume decision is the operator's second, separate step.
	w := f.do("POST", o.path("/resume"), `{"decision":"resume","justification":"continue with the authorized retry"}`, f.token)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"accepted"`) {
		t.Fatalf("resume after the retry decision: %d %s", w.Code, w.Body.String())
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_recovery_holds WHERE task_id=$1`); n != 0 {
		t.Fatal("accepted resume left the hold")
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_operator_decisions WHERE task_id=$1 AND decision='resume' AND outcome='accepted' AND justification='continue with the authorized retry'`); n != 1 {
		t.Fatalf("%d accepted resume decisions recorded", n)
	}
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_resume_claims WHERE task_id=$1 AND outcome='resumed' AND actor_subject='ARTEX'`); n != 1 {
		t.Fatalf("%d resumed claims", n)
	}
	// No model is configured in this fixture, so nothing can have been asked to
	// run; the runner saw nothing new and the original is unchanged.
	if n := o.count(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`); n != 1 {
		t.Fatalf("%d admissions after resume", n)
	}
	if receipt, err := f.ledger.Get(ctx, o.task.ID, o.exec); err != nil || receipt.State != "started" {
		t.Fatalf("original receipt after resume: %+v %v", receipt, err)
	}
	var state string
	if err := f.m.pg.QueryRowContext(ctx, `SELECT state FROM chatgpt_plan_tool_calls WHERE response_id=$1 AND tool_use_id='call_1'`, o.response).Scan(&state); err != nil || state != db.PlanCallUncertain {
		t.Fatalf("original call after resume: %s %v", state, err)
	}
}
