package server

import (
	"encoding/json"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// The recovery list shows an operator their own guarded tasks, the ones that
// wait for a decision first, and nothing of anyone else's.
func TestPlanOperatorTaskListIsTheOwnersOnly(t *testing.T) {
	f := newPlanOpFixture(t)
	first := f.uncertain("ARTEX", "started")
	second := f.uncertain("ARTEX", "started")
	theirs := f.uncertain("someone-else", "started")
	plain, err := f.m.CreateTaskWithOptions("plain", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, plain.ID) })
	const path = "/api/chatgpt-plan/recovery/tasks"
	stale, err := signJWTVersion(f.s.jwtKey, 7)
	if err != nil {
		t.Fatal(err)
	}
	for name, bearer := range map[string]string{"no session": "", "forged": "x", "other password version": stale} {
		if w := f.do("GET", path, "", bearer); w.Code != 401 {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	list := func() map[int64]db.ChatGPTPlanOperatorTask {
		t.Helper()
		w := f.do("GET", path, "", f.token)
		if w.Code != 200 {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		var out struct{ Tasks []db.ChatGPTPlanOperatorTask }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		m := map[int64]db.ChatGPTPlanOperatorTask{}
		for _, o := range out.Tasks {
			m[o.TaskID] = o
		}
		return m
	}
	got := list()
	if _, ok := got[theirs.id]; ok {
		t.Fatal("a task of another account is listed")
	}
	for _, o := range []*planOpTask{first, second} {
		e, ok := got[o.id]
		if !ok || !e.Held || !e.NeedsDecision || e.UncertainCalls != 1 || e.Consent != "current" {
			t.Fatalf("task %d: %+v listed=%v", o.id, e, ok)
		}
	}
	for id := range got {
		if id != first.id && id != second.id {
			// Other tests of this database may have left ARTEX-owned tasks;
			// none of them may be the plain or the foreign one.
			if e := got[id]; e.Name == "plain" {
				t.Fatalf("an unguarded task is listed: %+v", e)
			}
		}
	}
	// What the list says follows the records.
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_run_authorizations SET expires_at=now()-interval '1 minute' WHERE task_id=$1`, first.id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.pg.Exec(`UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, second.id); err != nil {
		t.Fatal(err)
	}
	got = list()
	if got[first.id].Consent != "expired" || got[second.id].Consent != "revoked" {
		t.Fatalf("consent in the list: %q %q", got[first.id].Consent, got[second.id].Consent)
	}
	// Listing changed nothing.
	first.untouched("listing")
	second.untouched("listing")
	theirs.untouched("listing")
}
