package db

import (
	"strings"
	"testing"
)

// The action journal row of a dispatched guarded action is neither changed nor
// removed while its task exists, whatever removes it: a direct statement or
// the cascade from deleting the intent node. It goes with the task.
func TestPlanActionJournalIsKeptWhileItsTaskExists(t *testing.T) {
	d, task, intent, _, _ := planActionFixture(t)
	ctx := t.Context()
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
		t.Fatal(err)
	}
	journal := func() (n int, at string) {
		t.Helper()
		if err := d.QueryRow(`SELECT count(*), COALESCE(max(first_dispatched_at)::text,'') FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1 AND intent_id=$2`, task.ID, intent).Scan(&n, &at); err != nil {
			t.Fatal(err)
		}
		return
	}
	_, first := journal()
	refused := func(what, want string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", what, err)
		}
		if n, at := journal(); n != 1 || at != first {
			t.Fatalf("%s changed the journal: %d %s", what, n, at)
		}
	}
	_, err := d.Exec(`UPDATE chatgpt_plan_sandbox_dispatches SET first_dispatched_at=now()+interval '1 hour' WHERE task_id=$1`, task.ID)
	refused("update", "append-only", err)
	_, err = d.Exec(`DELETE FROM chatgpt_plan_sandbox_dispatches WHERE task_id=$1`, task.ID)
	refused("delete", "kept while its task exists", err)
	// Deleting the intent node would take the row with it through the cascade.
	_, err = d.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, intent)
	refused("intent node delete", "kept while its task exists", err)
	if _, err := d.Exploration(task.ExplorationID).CancelIntent(intent); err == nil {
		t.Fatal("graph edit removed a dispatched guarded intent")
	}
	if n, at := journal(); n != 1 || at != first {
		t.Fatalf("graph edit changed the journal: %d %s", n, at)
	}
	// A second dispatch of the same intent without a journaled call is refused
	// and leaves the row as it was.
	if err := d.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err == nil {
		t.Fatal("the same intent was dispatched twice")
	}
	if n, at := journal(); n != 1 || at != first {
		t.Fatalf("repeat mark changed the journal: %d %s", n, at)
	}
	// The journal goes with its task.
	if _, err := d.DeleteTaskCascade(task.ID, false, false); err != nil {
		t.Fatalf("task delete: %v", err)
	}
	if n, _ := journal(); n != 0 {
		t.Fatalf("journal outlived its task: %d", n)
	}
}
