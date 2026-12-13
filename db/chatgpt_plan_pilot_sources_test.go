package db

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// A pilot task has no source tasks: the read tools of a pilot task return a
// source task's records. The two statements that could bring the state about
// (make the task a pilot; give the task a source) are checked against each
// other, and the checks must hold when the two run in concurrent
// transactions, where neither sees the other's uncommitted row.

const pilotSourcesTarget = "http://192.0.2.10:8080/proof"

func pilotSourcesDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func pilotSourcesTasks(t *testing.T, d *DB) (task, source int64) {
	t.Helper()
	a, err := d.CreateTaskWithOptions("20D pilot candidate", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.CreateTaskWithOptions("20D source candidate", "synthetic", TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM tasks WHERE id IN ($1,$2)`, a.ID, b.ID) })
	return a.ID, b.ID
}

const (
	pilotSourcesInsertPilot    = `INSERT INTO chatgpt_plan_pilot_tasks(task_id,target_url,target_ip,prepared_by,tool_tier) VALUES($1,$2,'192.0.2.10'::inet,'ARTEX',1)`
	pilotSourcesInsertRelation = `INSERT INTO task_relations(task_id,source_task_id) VALUES($1,$2)`
)

func pilotSourcesState(t *testing.T, d *DB, task int64) (pilot, related bool) {
	t.Helper()
	if err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM chatgpt_plan_pilot_tasks WHERE task_id=$1), EXISTS(SELECT 1 FROM task_relations WHERE task_id=$1)`, task).Scan(&pilot, &related); err != nil {
		t.Fatal(err)
	}
	return pilot, related
}

// One transaction has written its row and not committed; the other then
// writes its own. Whichever comes first, the second waits for the first and
// is then refused, so that both rows never exist.
func TestPlanPilotSourceGuardHoldsAcrossOpenTransactions(t *testing.T) {
	d := pilotSourcesDB(t)
	ctx := t.Context()
	for _, order := range []string{"relation first", "pilot first"} {
		t.Run(order, func(t *testing.T) {
			task, source := pilotSourcesTasks(t, d)
			first, second := pilotSourcesInsertRelation, pilotSourcesInsertPilot
			firstArgs, secondArgs := []any{task, source}, []any{task, pilotSourcesTarget}
			if order == "pilot first" {
				first, second, firstArgs, secondArgs = second, first, secondArgs, firstArgs
			}
			txA, err := d.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer txA.Rollback() //nolint:errcheck
			if _, err := txA.ExecContext(ctx, first, firstArgs...); err != nil {
				t.Fatalf("the first statement was refused: %v", err)
			}
			done := make(chan error, 1)
			go func() {
				txB, err := d.BeginTx(context.Background(), nil)
				if err != nil {
					done <- err
					return
				}
				if _, err := txB.ExecContext(context.Background(), second, secondArgs...); err != nil {
					_ = txB.Rollback()
					done <- err
					return
				}
				done <- txB.Commit()
			}()
			select {
			case err := <-done:
				t.Fatalf("the second statement did not wait for the open transaction (result: %v)", err)
			case <-time.After(700 * time.Millisecond):
			}
			if err := txA.Commit(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("the second statement was accepted after the first committed")
				}
				t.Logf("%s: the second statement was refused: %v", order, err)
			case <-time.After(20 * time.Second):
				t.Fatal("the second statement never returned")
			}
			pilot, related := pilotSourcesState(t, d, task)
			if pilot && related {
				t.Fatal("the task is a pilot and has a source task")
			}
			if pilot != (order == "pilot first") || related != (order == "relation first") {
				t.Fatalf("state after %s: pilot=%v related=%v", order, pilot, related)
			}
		})
	}
	// A first transaction that rolls back leaves the second free to proceed.
	task, source := pilotSourcesTasks(t, d)
	txA, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := txA.ExecContext(ctx, pilotSourcesInsertRelation, task, source); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- d.CreateChatGPTPlanPilotTaskTier(context.Background(), task, pilotSourcesTarget, netip.MustParseAddr("192.0.2.10"), "ARTEX", 1)
	}()
	time.Sleep(300 * time.Millisecond)
	if err := txA.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("after the rollback the pilot record was refused: %v", err)
	}
	if pilot, related := pilotSourcesState(t, d, task); !pilot || related {
		t.Fatalf("state after the rollback: pilot=%v related=%v", pilot, related)
	}
}

// Many pairs racing without any coordination: never both rows, always
// exactly one, and an ordinary task's relations are not slowed into errors.
func TestPlanPilotSourceGuardUnderConcurrentWrites(t *testing.T) {
	d := pilotSourcesDB(t)
	const rounds = 60
	var pilots, relations int
	for n := 0; n < rounds; n++ {
		task, source := pilotSourcesTasks(t, d)
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, stmt := range []struct {
			q    string
			args []any
		}{{pilotSourcesInsertPilot, []any{task, pilotSourcesTarget}}, {pilotSourcesInsertRelation, []any{task, source}}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = d.Exec(stmt.q, stmt.args...)
			}()
		}
		close(start)
		wg.Wait()
		pilot, related := pilotSourcesState(t, d, task)
		if pilot && related {
			t.Fatalf("round %d: the task is a pilot and has a source task (errors: %v / %v)", n, errs[0], errs[1])
		}
		if pilot == related {
			t.Fatalf("round %d: neither statement succeeded: %v / %v", n, errs[0], errs[1])
		}
		if (errs[0] == nil) != pilot || (errs[1] == nil) != related {
			t.Fatalf("round %d: results disagree with the stored state: pilot=%v (%v) related=%v (%v)", n, pilot, errs[0], related, errs[1])
		}
		if pilot {
			pilots++
		} else {
			relations++
		}
	}
	t.Logf("%d rounds: the pilot record won %d, the relation %d", rounds, pilots, relations)
	// Tasks that are not pilots: concurrent relations of several tasks to
	// one source, and several sources of one task, are all accepted.
	_, source := pilotSourcesTasks(t, d)
	var wg sync.WaitGroup
	fail := make(chan error, 16)
	for n := 0; n < 8; n++ {
		task, other := pilotSourcesTasks(t, d)
		for _, src := range []int64{source, other} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := d.Exec(pilotSourcesInsertRelation, task, src); err != nil {
					fail <- err
				}
			}()
		}
	}
	wg.Wait()
	close(fail)
	for err := range fail {
		t.Errorf("an ordinary task relation was refused: %v", err)
	}
}
