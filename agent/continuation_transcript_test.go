package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// An orderly panel stop writes an answer into the transcript for a call that
// was in fact suspended. Before the conversation is restored, that answer is
// dropped when the journal does not back it, and kept when a refusal does.
func TestReconcileTranscriptDropsOnlyUnbackedAnswers(t *testing.T) {
	f := newContinuationFixture(t)
	c, ctx := f.process(t, true)
	if _, _, _, err := c.Provider(&planCountingProvider{}).Complete(ctx, llm.CompletionRequest{}); err != nil {
		t.Fatal(err)
	}
	const session = "exp-worker"
	dir := t.TempDir()
	store := transcript.NewStore(dir)
	path := store.MainPath(session)
	write := func() {
		t.Helper()
		_ = os.Remove(path)
		w := store.NewWriter(session, "")
		w.RecordMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "start"}}}, llm.Usage{})
		w.RecordMessage(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "call_1", Name: "effect", Input: json.RawMessage(`{"n":1}`)}}}, llm.Usage{})
		w.RecordMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call_1", "Blocked by hook: manual approval not granted", true)}}, llm.Usage{})
		if err := w.Err(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	records := func() int {
		t.Helper()
		recs, err := store.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return len(recs)
	}
	reconcile := func(want int, why string) {
		t.Helper()
		write()
		if err := c.reconcileTranscript(ctx, store, session); err != nil {
			t.Fatal(err)
		}
		if got := records(); got != want {
			t.Fatalf("%s: %d records, want %d", why, got, want)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: transcript mode %v %v", why, info.Mode(), err)
		}
	}

	// Refused without an approval request (a rule or a permission check): kept.
	reconcile(3, "no approval request")

	// An approval request nobody decided: the answer is not a decision.
	approval, err := f.d.CreateInterceptPending(0, 0, strconv.FormatInt(f.task.ID, 10), "work#1", "effect", []byte(`{"n":1}`), "ask",
		&db.InterceptAudit{ToolUseID: "call_1", Correlation: "exact", InputDigest: "x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, approval) })
	reconcile(2, "undecided approval request")
	kept, err := store.Load(filepath.Join(dir, session+".suspended.jsonl"))
	if err != nil || len(kept) != 1 || kept[0].Message == nil || kept[0].Message.Content[0].ToolUseID != "call_1" {
		t.Fatalf("dropped records were not kept: %+v %v", kept, err)
	}
	// Restored, the conversation ends at the model's call, as after a kill.
	recs, _ := store.Load(path)
	if msgs, _ := transcript.Messages(recs); len(msgs) != 2 || len(msgs[1].ToolUses()) != 1 {
		t.Fatalf("restored conversation: %+v", msgs)
	}

	// A person refused it: the answer stands.
	if ok, err := f.d.ResolveIntercept(approval, "denied", "deny", "no", "human"); err != nil || !ok {
		t.Fatalf("deny: %v %v", ok, err)
	}
	reconcile(3, "refused by a person")

	// Entered, with no recorded result: "interrupted" is not a result.
	if _, err := f.d.BeginChatGPTPlanToolCall(ctx, f.task.ID, session, "call_1", "effect", json.RawMessage(`{"n":1}`), f.intent); err != nil {
		t.Fatal(err)
	}
	reconcile(2, "entered call without a result")

	// No transcript, no session, no continuation: nothing to do, no error.
	_ = os.Remove(path)
	if err := c.reconcileTranscript(ctx, store, session); err != nil {
		t.Fatal(err)
	}
	if err := (*Continuation)(nil).reconcileTranscript(ctx, store, session); err != nil {
		t.Fatal(err)
	}
}

// Reconciling is idempotent and survives a crash in the middle: the dropped
// records are kept once, the transcript ends up cut once, and an unreadable
// side file left by an earlier crash does not block the task.
func TestReconcileTranscriptIsIdempotentAcrossACrash(t *testing.T) {
	f := newContinuationFixture(t)
	c, ctx := f.process(t, true)
	if _, _, _, err := c.Provider(&planCountingProvider{}).Complete(ctx, llm.CompletionRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.BeginChatGPTPlanToolCall(ctx, f.task.ID, "exp-worker", "call_1", "effect", json.RawMessage(`{"n":1}`), f.intent); err != nil {
		t.Fatal(err)
	}
	const session = "exp-worker"
	dir := t.TempDir()
	store := transcript.NewStore(dir)
	path, side := store.MainPath(session), filepath.Join(dir, session+".suspended.jsonl")
	w := store.NewWriter(session, "")
	w.RecordMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "start"}}}, llm.Usage{})
	w.RecordMessage(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "call_1", Name: "effect", Input: json.RawMessage(`{"n":1}`)}}}, llm.Usage{})
	w.RecordMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call_1", "tool execution interrupted", true)}}, llm.Usage{})
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	count := func(p string) int {
		t.Helper()
		recs, err := store.Load(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		return len(recs)
	}
	check := func(when string) {
		t.Helper()
		if got := count(path); got != 2 {
			t.Fatalf("%s: transcript has %d records, want 2", when, got)
		}
		if got := count(side); got != 1 {
			t.Fatalf("%s: side file has %d records, want 1", when, got)
		}
		if left, _ := filepath.Glob(path + ".reconcile-*"); len(left) != 0 {
			t.Fatalf("%s: temporary files left behind: %v", when, left)
		}
	}
	// Twice in a row.
	for n := 0; n < 2; n++ {
		if err := c.reconcileTranscript(ctx, store, session); err != nil {
			t.Fatal(err)
		}
		check("run " + strconv.Itoa(n+1))
	}
	// A crash after the records were kept and before the transcript was
	// replaced: the transcript is back as it was, with a temporary file left.
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".reconcile-crashed", []byte("{\"uuid\":\"half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcileTranscript(ctx, store, session); err != nil {
		t.Fatal(err)
	}
	check("after a crash before the rename")
	// A crash while the side file was being written: its last line is cut.
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	fh, err := os.OpenFile(side, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fh.WriteString("{\"uuid\":\"cut-sho")
	fh.Close()
	if err := c.reconcileTranscript(ctx, store, session); err != nil {
		t.Fatalf("an unreadable side file blocked the reconciliation: %v", err)
	}
	check("after a crash inside the side file")
	if aside, _ := filepath.Glob(side + ".unreadable-*"); len(aside) != 1 {
		t.Fatalf("the unreadable side file was not set aside: %v", aside)
	}
}
