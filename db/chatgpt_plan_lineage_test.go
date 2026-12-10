package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type lineageStep struct {
	d        *DB
	task     *Task
	intent   int64
	exec     string
	approval int64
	toolUse  string
}

func lineageExchangeID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "scoped-" + hex.EncodeToString(b[:])
}

// lineageIntent adds a running intent with a dispatch marker to the task.
func lineageIntent(t *testing.T, d *DB, task *Task) int64 {
	t.Helper()
	store := d.Exploration(task.ExplorationID)
	intent, err := store.AddIntent(map[string]any{"summary": "synthetic GET " + uuid.NewString()}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if token, err := store.ClaimIntentToken(intent, "worker"); err != nil || token == "" {
		t.Fatalf("claim %q: %v", token, err)
	}
	return intent
}

// lineageAction journals the action, records an approval decided by decider,
// admits a runner execution and binds the tool call to its approval.
func lineageAction(t *testing.T, d *DB, task *Task, intent int64, decider string) lineageStep {
	t.Helper()
	ctx := t.Context()
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
		t.Fatal(err)
	}
	step := lineageStep{d: d, task: task, intent: intent, exec: uuid.NewString(), toolUse: "call_" + uuid.NewString()}
	var err error
	step.approval, err = d.CreateInterceptPending(0, 0, strconv.FormatInt(task.ID, 10), "worker", "fixture_http_get", []byte(`{}`), "fixture approval",
		&InterceptAudit{RunID: "run-" + uuid.NewString(), ToolUseID: step.toolUse, Correlation: "exact", InputDigest: strings.Repeat("c", 64)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, step.approval) })
	if decider != "" {
		if ok, err := d.ResolveInterceptBy(step.approval, "allowed", "allow", "fixture decision", decider, "ARTEX", "local"); err != nil || !ok {
			t.Fatalf("resolve approval: %v %v", ok, err)
		}
	}
	if err := d.BindChatGPTPlanRunnerAdmission(ctx, task.ID, intent, step.exec, strings.Repeat("a", 64), 1); err != nil {
		t.Fatal(err)
	}
	return step
}

func (s lineageStep) capture(t *testing.T, complete bool) string {
	t.Helper()
	id := lineageExchangeID(t)
	if err := s.d.RecordChatGPTPlanExecutionCapture(t.Context(), strconv.FormatInt(s.task.ID, 10), s.exec, id, strings.Repeat("d", 64), complete); err != nil {
		t.Fatal(err)
	}
	return id
}

func (s lineageStep) seal(t *testing.T, exclusive, sealed bool) {
	t.Helper()
	if err := s.d.RecordChatGPTPlanExecutionSession(t.Context(), s.task.ID, s.intent, s.exec, "worker-"+s.exec, "proxy-"+s.exec, exclusive, sealed); err != nil {
		t.Fatal(err)
	}
}

// lineageFinding records a finding of the task bound to the given exchanges.
func lineageFinding(t *testing.T, d *DB, task *Task, intent int64, exchanges ...string) *RecordedFinding {
	t.Helper()
	var prepared []PreparedTrafficEvidence
	for _, id := range exchanges {
		snapshot := TrafficEvidenceSnapshot{SourceTrafficID: id, CapturedAt: 1, URL: "http://192.168.122.1/" + id, Method: "GET", Status: 200,
			ReqHead: "GET / HTTP/1.1\n", RespHead: "HTTP 200\n", ReqHash: strings.Repeat("e", 64), RespHash: strings.Repeat("f", 64)}.Normalize()
		snapshot.ID = TrafficSnapshotID(snapshot)
		prepared = append(prepared, PreparedTrafficEvidence{Ref: TrafficRef{TrafficID: id, Role: "proof"}, Snapshot: snapshot})
		t.Cleanup(func() { d.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id=$1`, snapshot.ID) })
	}
	var finding *RecordedFinding
	err := d.WithEvidenceTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		finding, err = RecordFindingTx(t.Context(), tx, RecordFindingInput{TaskID: task.ID, ExplorationID: task.ExplorationID, IntentID: intent,
			Worker: "fixture", Name: "lineage " + uuid.NewString(), Severity: "low"}, prepared)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id=$1`, finding.FindingID) })
	return finding
}

func lineageVerify(ctx context.Context, d *DB, finding int64) error {
	return d.SetFindingVerification(finding, VerificationVerified, 3, "synthetic quote")
}

func expectBlocked(t *testing.T, d *DB, finding int64, why string) {
	t.Helper()
	ctx := t.Context()
	if complete, err := d.FindingPlanLineageComplete(ctx, finding); err != nil || complete {
		t.Fatalf("%s: lineage complete=%v err=%v", why, complete, err)
	}
	if blocked, err := d.FindingPlanProvenanceBlocked(ctx, finding); err != nil || !blocked {
		t.Fatalf("%s: blocked=%v err=%v", why, blocked, err)
	}
	if err := lineageVerify(ctx, d, finding); err == nil || !strings.Contains(err.Error(), PlanProvenanceBlockedReason) {
		t.Fatalf("%s: verification accepted: %v", why, err)
	}
	if _, err := d.Exec(`UPDATE findings SET verification_status='verified' WHERE id=$1`, finding); err == nil {
		t.Fatalf("%s: direct SQL verification accepted", why)
	}
}

func TestPlanCompleteLineageOpensGateForThatFindingOnly(t *testing.T) {
	d, task, intentA, _, credential := planActionFixture(t)
	ctx := t.Context()
	a := lineageAction(t, d, task, intentA, "human")
	if bound, err := d.BindChatGPTPlanActionCall(ctx, task.ID, intentA, a.toolUse); err != nil || !bound {
		t.Fatalf("bind call: %v %v", bound, err)
	}
	exchangeA := a.capture(t, true)
	incompleteA := a.capture(t, false)
	a.seal(t, true, true)

	// A second execution of the same task, with its own approval and capture.
	// The journal admits a further action only after the previous intent ended.
	if _, err := d.Exec(`UPDATE exploration_nodes SET state='done' WHERE id=$1`, intentA); err != nil {
		t.Fatal(err)
	}
	intentB := lineageIntent(t, d, task)
	b := lineageAction(t, d, task, intentB, "human")
	if bound, err := d.BindChatGPTPlanActionCall(ctx, task.ID, intentB, b.toolUse); err != nil || !bound {
		t.Fatalf("bind second call: %v %v", bound, err)
	}
	exchangeB := b.capture(t, true)
	b.seal(t, true, true)

	captureA, _, _ := d.ChatGPTPlanExecutionCapture(ctx, exchangeA)
	captureB, _, _ := d.ChatGPTPlanExecutionCapture(ctx, exchangeB)
	if captureA.ExecutionID != a.exec || captureA.IntentID != intentA || captureB.ExecutionID != b.exec || captureB.IntentID != intentB {
		t.Fatalf("captures not distinguishable: %+v %+v", captureA, captureB)
	}

	complete := lineageFinding(t, d, task, intentA, exchangeA)
	if ok, err := d.FindingPlanLineageComplete(ctx, complete.FindingID); err != nil || !ok {
		t.Fatalf("complete lineage rejected: %v %v", ok, err)
	}
	if blocked, err := d.FindingPlanProvenanceBlocked(ctx, complete.FindingID); err != nil || blocked {
		t.Fatalf("complete lineage still blocked: %v %v", blocked, err)
	}
	if err := lineageVerify(ctx, d, complete.FindingID); err != nil {
		t.Fatalf("complete lineage could not verify: %v", err)
	}

	expectBlocked(t, d, lineageFinding(t, d, task, intentA).FindingID, "no evidence binding")
	expectBlocked(t, d, lineageFinding(t, d, task, intentA, incompleteA).FindingID, "incomplete capture")
	expectBlocked(t, d, lineageFinding(t, d, task, intentA, lineageExchangeID(t)).FindingID, "exchange without capture row")
	expectBlocked(t, d, lineageFinding(t, d, task, intentA, exchangeA, lineageExchangeID(t)).FindingID, "one binding without lineage")

	// The still-guarded task keeps the gate after its account is deleted.
	if _, err := d.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, credential.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.FindingPlanLineageComplete(ctx, complete.FindingID); err != nil || !ok {
		t.Fatalf("recorded lineage lost with account: %v %v", ok, err)
	}

	// A new binding without lineage withdraws an existing verification.
	extra := TrafficEvidenceSnapshot{SourceTrafficID: lineageExchangeID(t), CapturedAt: 1, URL: "http://192.168.122.1/extra", Method: "GET", Status: 200,
		ReqHead: "GET / HTTP/1.1\n", RespHead: "HTTP 200\n", ReqHash: strings.Repeat("1", 64), RespHash: strings.Repeat("2", 64)}.Normalize()
	extra.ID = TrafficSnapshotID(extra)
	t.Cleanup(func() {
		d.Exec(`DELETE FROM findings WHERE id=$1`, complete.FindingID)
		d.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id=$1`, extra.ID)
	})
	if err := d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		return AddFindingTrafficTx(tx, complete.FindingID, []PreparedTrafficEvidence{{Ref: TrafficRef{TrafficID: extra.SourceTrafficID, Role: "proof"}, Snapshot: extra}})
	}); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := verificationOf(t, d, complete.FindingID); status != VerificationBlocked {
		t.Fatalf("verification survived an unproven binding: %s", status)
	}
	expectBlocked(t, d, complete.FindingID, "unproven binding added")
}

func TestPlanLineageRejectsEveryMissingOrForgedEdge(t *testing.T) {
	type variant struct {
		name                         string
		decider                      string
		bindCall, session            bool
		exclusive, sealed            bool
		tamper                       func(t *testing.T, s lineageStep)
		expectCallBound, wantBlocked bool
	}
	for _, v := range []variant{
		{name: "control", decider: "human", bindCall: true, session: true, exclusive: true, sealed: true, expectCallBound: true},
		{name: "no tool call edge", decider: "human", session: true, exclusive: true, sealed: true, wantBlocked: true},
		{name: "approval by rule", decider: "rule", bindCall: true, session: true, exclusive: true, sealed: true, wantBlocked: true},
		{name: "approval by model", decider: "model", bindCall: true, session: true, exclusive: true, sealed: true, wantBlocked: true},
		{name: "approval still pending", bindCall: true, session: true, exclusive: true, sealed: true, wantBlocked: true},
		{name: "no session", decider: "human", bindCall: true, expectCallBound: true, wantBlocked: true},
		{name: "session not exclusive", decider: "human", bindCall: true, session: true, sealed: true, expectCallBound: true, wantBlocked: true},
		{name: "session not sealed", decider: "human", bindCall: true, session: true, exclusive: true, expectCallBound: true, wantBlocked: true},
		{name: "approval altered afterwards", decider: "human", bindCall: true, session: true, exclusive: true, sealed: true, expectCallBound: true, wantBlocked: true,
			tamper: func(t *testing.T, s lineageStep) {
				if _, err := s.d.Exec(`UPDATE intercept_pending SET audit=audit||'{"tool_use_id":"call_other"}'::jsonb WHERE id=$1`, s.approval); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "approval removed afterwards", decider: "human", bindCall: true, session: true, exclusive: true, sealed: true, expectCallBound: true, wantBlocked: true,
			tamper: func(t *testing.T, s lineageStep) {
				if _, err := s.d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, s.approval); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(v.name, func(t *testing.T) {
			d, task, intent, _, _ := planActionFixture(t)
			ctx := t.Context()
			s := lineageAction(t, d, task, intent, v.decider)
			if v.bindCall {
				bound, err := d.BindChatGPTPlanActionCall(ctx, task.ID, intent, s.toolUse)
				if err != nil || bound != v.expectCallBound {
					t.Fatalf("bind call: bound=%v err=%v want %v", bound, err, v.expectCallBound)
				}
			}
			exchange := s.capture(t, true)
			if v.session {
				s.seal(t, v.exclusive, v.sealed)
			}
			if v.tamper != nil {
				v.tamper(t, s)
			}
			finding := lineageFinding(t, d, task, intent, exchange)
			if v.wantBlocked {
				expectBlocked(t, d, finding.FindingID, v.name)
				return
			}
			if err := lineageVerify(ctx, d, finding.FindingID); err != nil {
				t.Fatalf("control lineage rejected: %v", err)
			}
		})
	}
}

func TestPlanLineageIdentityCannotBeForgedReassignedOrMutated(t *testing.T) {
	d, taskA, intentA, _, _ := planActionFixture(t)
	_, taskB, intentB, _, _ := planActionFixture(t)
	ctx := t.Context()
	a := lineageAction(t, d, taskA, intentA, "human")
	b := lineageAction(t, d, taskB, intentB, "human")
	for _, s := range []lineageStep{a, b} {
		if bound, err := d.BindChatGPTPlanActionCall(ctx, s.task.ID, s.intent, s.toolUse); err != nil || !bound {
			t.Fatalf("bind call: %v %v", bound, err)
		}
	}
	taskAText, taskBText := strconv.FormatInt(taskA.ID, 10), strconv.FormatInt(taskB.ID, 10)
	digest := strings.Repeat("d", 64)

	// Forged or foreign execution identifiers.
	for name, c := range map[string]struct{ task, exec string }{
		"unknown execution":             {taskAText, uuid.NewString()},
		"malformed execution":           {taskAText, "not-a-uuid"},
		"task B claims task A's run":    {taskBText, a.exec},
		"task A claims task B's run":    {taskAText, b.exec},
		"unknown task":                  {"999999999", a.exec},
		"non-numeric task":              {"task-a", a.exec},
		"nil execution":                 {taskAText, uuid.Nil.String()},
		"execution with trailing bytes": {taskAText, a.exec + "0"},
	} {
		if err := d.RecordChatGPTPlanExecutionCapture(ctx, c.task, c.exec, lineageExchangeID(t), digest, true); !errors.Is(err, ErrChatGPTPlanLineage) {
			t.Fatalf("%s: capture accepted or wrong error: %v", name, err)
		}
	}

	exchangeA := a.capture(t, true)
	// Redelivery is idempotent only when nothing differs.
	if err := d.RecordChatGPTPlanExecutionCapture(ctx, taskAText, a.exec, exchangeA, digest, true); err != nil {
		t.Fatalf("identical redelivery refused: %v", err)
	}
	for name, redelivery := range map[string]func() error{
		"other execution": func() error {
			return d.RecordChatGPTPlanExecutionCapture(ctx, taskBText, b.exec, exchangeA, digest, true)
		},
		"other digest": func() error {
			return d.RecordChatGPTPlanExecutionCapture(ctx, taskAText, a.exec, exchangeA, strings.Repeat("9", 64), true)
		},
		"other completeness": func() error {
			return d.RecordChatGPTPlanExecutionCapture(ctx, taskAText, a.exec, exchangeA, digest, false)
		},
	} {
		if err := redelivery(); !errors.Is(err, ErrChatGPTPlanLineage) {
			t.Fatalf("%s: exchange re-attributed: %v", name, err)
		}
	}
	if stored, _, _ := d.ChatGPTPlanExecutionCapture(ctx, exchangeA); stored.ExecutionID != a.exec || stored.TaskID != taskA.ID {
		t.Fatalf("exchange owner changed: %+v", stored)
	}

	// The session of one execution cannot be recorded for another action.
	if err := d.RecordChatGPTPlanExecutionSession(ctx, taskB.ID, intentB, a.exec, "worker", "proxy", true, true); !errors.Is(err, ErrChatGPTPlanLineage) {
		t.Fatalf("session recorded for a foreign execution: %v", err)
	}
	a.seal(t, true, true)
	if err := d.RecordChatGPTPlanExecutionSession(ctx, taskA.ID, intentA, a.exec, "worker-"+a.exec, "proxy-"+a.exec, true, false); !errors.Is(err, ErrChatGPTPlanLineage) {
		t.Fatalf("session statement changed: %v", err)
	}
	// A sealed execution accepts no further captures.
	if err := d.RecordChatGPTPlanExecutionCapture(ctx, taskAText, a.exec, lineageExchangeID(t), digest, true); !errors.Is(err, ErrChatGPTPlanLineage) {
		t.Fatalf("capture accepted after seal: %v", err)
	}
	b.seal(t, true, true)

	// Task B cannot prove a finding with task A's exchange, and execution
	// ownership cannot be rewritten to make it so.
	crossTask := lineageFinding(t, d, taskB, intentB, exchangeA)
	expectBlocked(t, d, crossTask.FindingID, "task B bound task A's exchange")
	for _, statement := range []string{
		`UPDATE chatgpt_plan_execution_captures SET task_id=` + taskBText + ` WHERE exchange_id='` + exchangeA + `'`,
		`UPDATE chatgpt_plan_execution_captures SET execution_id='` + b.exec + `' WHERE exchange_id='` + exchangeA + `'`,
		`UPDATE chatgpt_plan_execution_captures SET complete=false WHERE exchange_id='` + exchangeA + `'`,
		`DELETE FROM chatgpt_plan_execution_captures WHERE exchange_id='` + exchangeA + `'`,
		`UPDATE chatgpt_plan_execution_sessions SET exclusive=false WHERE execution_id='` + a.exec + `'`,
		`DELETE FROM chatgpt_plan_execution_sessions WHERE execution_id='` + a.exec + `'`,
		`UPDATE chatgpt_plan_action_calls SET approval_id=0 WHERE task_id=` + taskAText,
		`DELETE FROM chatgpt_plan_action_calls WHERE task_id=` + taskAText,
	} {
		if _, err := d.Exec(statement); err == nil {
			t.Fatalf("lineage record was mutable: %s", statement)
		}
	}
	// A tool call cannot be bound twice or to another approval.
	if bound, err := d.BindChatGPTPlanActionCall(ctx, taskA.ID, intentA, b.toolUse); err != nil || bound {
		t.Fatalf("task A bound task B's tool call: %v %v", bound, err)
	}

	own := lineageFinding(t, d, taskA, intentA, exchangeA)
	if err := lineageVerify(ctx, d, own.FindingID); err != nil {
		t.Fatalf("owning task could not verify: %v", err)
	}
	// Reassigning the verified finding to task B withdraws nothing silently:
	// the hold names task A, so the verifier rejects it under task B.
	if _, err := d.Exec(`UPDATE findings SET task_id=$1 WHERE id=$2`, taskB.ID, own.FindingID); err == nil {
		t.Fatal("verified finding moved to another task and stayed verified")
	}
	// Deleting the task removes the lineage; the finding survives, held.
	if err := d.DeleteTask(taskA.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := d.ChatGPTPlanExecutionCapture(ctx, exchangeA); err != nil || found {
		t.Fatalf("lineage outlived its task: %v %v", found, err)
	}
	if status, _, _ := verificationOf(t, d, own.FindingID); status != VerificationBlocked {
		t.Fatalf("finding kept %q after its lineage was deleted", status)
	}
	expectBlocked(t, d, own.FindingID, "task deleted")
}
