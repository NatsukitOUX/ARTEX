package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// reconcileTranscript makes a guarded task's stored conversation agree with
// its journal before the conversation is restored.
//
// When a panel is stopped in an orderly way (not killed), the agent loop is
// cancelled while a tool call waits for approval or runs, and the loop writes
// a result for that call into the transcript: "approval not granted" or "tool
// execution interrupted". Neither is true. Nobody decided the approval, and
// the journal holds no result for the call. Restored as written, the model
// would be told its call was refused, and the suspended call would never
// continue.
//
// The journal is the authority. A result in the transcript is dropped, with
// everything after it, when it answers a call of the session's suspended model
// response that
//   - was entered and has no recorded result (executing), or
//   - was never entered and has an approval request that is undecided, or
//     that a person allowed (before, during or after the restart).
//
// The conversation then ends where it does after a kill: at the model's
// response, which the continuation provider hands out again, so the call
// waits on its original approval request or is classified from its receipt.
// A call a human refused, or a rule refused, keeps its answer.
//
// The dropped records are kept in <session>.suspended.jsonl beside the
// transcript, so nothing the task wrote is lost. The change is durable
// (files and directory synced) and idempotent, including across a crash at
// any point of it.
func (c *Continuation) reconcileTranscript(ctx context.Context, store *transcript.Store, sessionID string) error {
	if c == nil || store == nil || sessionID == "" {
		return nil
	}
	open, err := c.DB.OpenChatGPTPlanModelResponse(ctx, c.TaskID, sessionID)
	if err != nil {
		return fmt.Errorf("read the suspended model response: %w", err)
	}
	if open == nil {
		return nil
	}
	unbacked := map[string]bool{}
	for _, call := range open.Calls {
		switch call.State {
		case db.PlanCallExecuting:
			unbacked[call.ToolUseID] = true
		case db.PlanCallReceived:
			pending, err := c.DB.ChatGPTPlanCallApprovalUnrefused(ctx, c.TaskID, call.ToolUseID)
			if err != nil {
				return fmt.Errorf("read the approval request of a suspended call: %w", err)
			}
			if pending {
				unbacked[call.ToolUseID] = true
			}
		}
	}
	if len(unbacked) == 0 {
		return nil
	}
	path := store.MainPath(sessionID)
	recs, err := store.Load(path)
	if err != nil {
		return err
	}
	cut := -1
	for n, r := range recs {
		if r.Message == nil || r.Message.Role != llm.RoleUser {
			continue
		}
		for _, b := range r.Message.Content {
			if b.Type == llm.BlockToolResult && unbacked[b.ToolUseID] {
				cut = n
				break
			}
		}
		if cut >= 0 {
			break
		}
	}
	if cut < 0 {
		return nil
	}
	// Order matters for a crash in the middle. The dropped records are made
	// durable first, then the transcript is replaced in one rename. A crash
	// between the two leaves the transcript as it was: the next run finds the
	// same answer, finds its records already kept (by UUID) and only does the
	// rename. A crash after the rename leaves nothing to do. Running this any
	// number of times gives the same two files.
	dir := filepath.Dir(path)
	if stale, _ := filepath.Glob(path + ".reconcile-*"); len(stale) > 0 {
		for _, f := range stale {
			_ = os.Remove(f)
		}
	}
	if err := keepSuspended(store, filepath.Join(dir, sessionID+".suspended.jsonl"), recs[cut:]); err != nil {
		return fmt.Errorf("keep the dropped transcript records: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".reconcile-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetEscapeHTML(false)
	for _, r := range recs[:cut] {
		if err := enc.Encode(r); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(dir)
}

// keepSuspended appends to the side file the records it does not hold yet,
// and makes them durable. A side file that cannot be read (a line cut short
// by an earlier crash) is set aside under another name, never deleted, and a
// new one is started: an unreadable side file must not keep a task from
// being resumed.
func keepSuspended(store *transcript.Store, side string, recs []transcript.Record) error {
	have := map[string]bool{}
	kept, err := store.Load(side)
	if err != nil {
		aside := fmt.Sprintf("%s.unreadable-%d", side, time.Now().UnixNano())
		if rerr := os.Rename(side, aside); rerr != nil {
			return fmt.Errorf("side file is unreadable (%v) and could not be set aside: %w", err, rerr)
		}
	}
	for _, r := range kept {
		have[r.UUID] = true
	}
	f, err := os.OpenFile(side, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	for _, r := range recs {
		if r.UUID != "" && have[r.UUID] {
			continue
		}
		if err := enc.Encode(r); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(side))
}

// syncDir makes a rename or a new file in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
