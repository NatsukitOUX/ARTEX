package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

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
// The dropped records are appended to <session>.suspended.jsonl beside the
// transcript, so nothing the task wrote is lost.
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
	if err := store.Append(filepath.Join(filepath.Dir(path), sessionID+".suspended.jsonl"), recs[cut:]...); err != nil {
		return fmt.Errorf("keep the dropped transcript records: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".reconcile-*")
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
	return os.Rename(tmp.Name(), path)
}
