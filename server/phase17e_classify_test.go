package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
)

// Only a receipt that restates the admitted execution exactly decides
// anything; a stale, foreign, missing or unknown receipt holds the action.
func TestPlanExecutionClassificationFailsClosed(t *testing.T) {
	const exec, other = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	digest := strings.Repeat("a", 64)
	admission := db.ChatGPTPlanAdmission{ExecutionID: exec, RequestDigest: digest}
	good := func(state string) sandbox.ExecutionReceipt {
		return sandbox.ExecutionReceipt{ID: exec, TaskID: "7", ActionKey: "plan-intent-9", RequestDigest: digest, State: state}
	}
	with := func(r sandbox.ExecutionReceipt, change func(*sandbox.ExecutionReceipt)) sandbox.ExecutionReceipt {
		change(&r)
		return r
	}
	for _, c := range []struct {
		name    string
		receipt sandbox.ExecutionReceipt
		err     error
		want    PlanActionClass
	}{
		{"reserved", good("reserved"), nil, PlanActionNotStarted},
		{"completed", good("completed"), nil, PlanActionCompleted},
		{"started", good("started"), nil, PlanActionUncertain},
		{"cancelled reservation", good("not_executed"), nil, PlanActionUncertain},
		{"unknown state", good("finished"), nil, PlanActionUncertain},
		{"empty state", good(""), nil, PlanActionUncertain},
		{"no receipt", sandbox.ExecutionReceipt{}, fmt.Errorf("lookup: %w", sandbox.ErrNotFound), PlanActionUncertain},
		{"runner unreachable", sandbox.ExecutionReceipt{}, errors.New("connection refused"), PlanActionUnavailable},
		{"receipt of another execution", with(good("completed"), func(r *sandbox.ExecutionReceipt) { r.ID = other }), nil, PlanActionUncertain},
		{"receipt of another task", with(good("reserved"), func(r *sandbox.ExecutionReceipt) { r.TaskID = "8" }), nil, PlanActionUncertain},
		{"receipt of another action", with(good("reserved"), func(r *sandbox.ExecutionReceipt) { r.ActionKey = "plan-intent-10" }), nil, PlanActionUncertain},
		{"stale request digest", with(good("reserved"), func(r *sandbox.ExecutionReceipt) { r.RequestDigest = strings.Repeat("b", 64) }), nil, PlanActionUncertain},
		{"completed for a different request", with(good("completed"), func(r *sandbox.ExecutionReceipt) { r.RequestDigest = "" }), nil, PlanActionUncertain},
	} {
		got, reason := classifyPlanExecution("7", 9, admission, c.receipt, c.err)
		if got != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, got, reason, c.want)
		}
		if got != PlanActionNotStarted && got != PlanActionCompleted && reason == "" {
			t.Errorf("%s: held without a recorded reason", c.name)
		}
	}
}
