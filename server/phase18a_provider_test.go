package server

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/faultpoint"
)

// The model endpoint fails for every request of the restarted panel, and then
// comes back. While it is down the interrupted conversation stops without
// repeating anything. Once it is back, the task continues only through the
// planner's ordinary rounds: the finished action, its approval, its execution
// and its finding are not produced a second time.
func TestPhase18AProviderRestoredAfterRestart(t *testing.T) {
	h := newP17eHarness(t)
	sc := h.scenario(t, "provider-restored")
	p1 := sc.start(faultpoint.PlanToolCompleted, "fixture_report_finding")
	sc.decide(p1, sc.waitApproval("pending"), true)
	sc.waitBarrier(p1)
	before := sc.snap()
	sc.kill(p1, "finding and binding stored", before)
	sc.dropNext.Store(1 << 20)
	p2 := sc.recover(p17eChildConfig{})
	sc.wantResumed(p2, 1)
	sc.waitFor("the interrupted conversation to stop", 150*time.Second, func() bool { return sc.dropped.Load() > 0 && sc.snap().Intent == "blocked" })
	down := sc.snap()
	sc.log("provider down", down)
	sc.dropNext.Store(0)
	deadline := time.Now().Add(120 * time.Second)
	var after p17eSnap
	for time.Now().Before(deadline) {
		after = sc.snap()
		// The goal is met a moment before the task is marked done.
		if after.Goal == "met" && after.Status == "done" {
			break
		}
		time.Sleep(time.Second)
	}
	sc.log("provider restored", after)
	if after.Hits != 1 || after.HTTPGetIssued != 1 || len(after.Approvals) != 1 || after.Dispatches != 1 || len(after.Admissions) != 1 || after.Findings != 1 || after.Bindings != 1 {
		t.Fatalf("restoring the provider repeated recorded work: %s", after)
	}
	if after.Goal != "met" || after.Status != "done" || !after.Lineage {
		t.Fatalf("the task did not finish on its recorded work once the provider was back: %s", after)
	}
	t.Logf("[%s] model requests cut while the provider was down: %d; finished without a second action", sc.name, sc.dropped.Load())
	sc.stop(p2)
}
