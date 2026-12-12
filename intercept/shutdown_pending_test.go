package intercept

import (
	"context"
	"testing"
	"time"
)

type testShutdownCause struct{}

func (testShutdownCause) Error() string         { return "shutdown" }
func (testShutdownCause) ProcessShutdown() bool { return true }

// A cancelled wait denies its approval request, except for a guarded Plan
// call interrupted by a panel shutdown: that call is suspended and continues
// on the same request after the restart, so the request stays pending and
// nobody's decision is invented. The call does not run in any of the cases.
func TestCancelledAskStaysPendingOnlyForASuspendedPlanCall(t *testing.T) {
	d := targetTestDB(t)
	ic := New(d)
	scope := taskScope(t, d, ic, time.Minute)
	cases := []struct {
		name   string
		resume bool
		cause  error
		want   string
	}{
		{"work cancelled", true, context.Canceled, "denied"},
		{"shutdown of an ordinary call", false, testShutdownCause{}, "denied"},
		{"shutdown of a suspended plan call", true, testShutdownCause{}, "pending"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := WithTaskContext(context.Background(), scope.TaskID, "work#1", nil)
			if c.resume {
				base = WithApprovalResume(base)
			}
			ctx, cancel := context.WithCancelCause(base)
			defer cancel(nil)
			allowed := make(chan bool, 1)
			go func() {
				allowed <- ic.HandleAsk(ctx, 0, Decision{Action: "ask", Message: c.name}, "Bash", []byte(`{"command":"id"}`))
			}()
			var id int64
			eventually(t, "the ask", func() bool {
				return d.QueryRow(`SELECT id FROM intercept_pending WHERE task_id=$1 AND status='pending' AND reason=$2`, scope.TaskID, c.name).Scan(&id) == nil
			})
			eventually(t, "the ask to wait", func() bool { return waiters(ic, id) == 1 })
			cancel(c.cause)
			select {
			case ok := <-allowed:
				if ok {
					t.Fatal("a cancelled ask allowed its call")
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the cancelled ask is still waiting")
			}
			row, err := d.GetInterceptDetail(id)
			if err != nil || row == nil || row.Status != c.want {
				t.Fatalf("row = %+v, %v; want status %q", row, err, c.want)
			}
			if c.want == "pending" {
				// Still a person's to decide, and decidable.
				if err := ic.Decide(id, false, "ARTEX", "198.51.100.10"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
