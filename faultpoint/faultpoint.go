// Package faultpoint names the places where a test may stop the process.
//
// Production code calls Hit at a boundary; nothing happens unless a test has
// installed a handler with Set. No environment variable, flag, file or request
// can install one: the only caller of Set is test code, which is not compiled
// into any ARTEX binary.
package faultpoint

import "sync/atomic"

// Checkpoints of a guarded ChatGPT Plan tool call.
const (
	// PlanBeforeApproval: the model response is stored, no approval requested yet.
	PlanBeforeApproval = "plan.approval.before_request"
	// PlanApprovalPending: the approval row exists and the call is waiting on it.
	PlanApprovalPending = "plan.approval.pending"
	// PlanAdmitted: approved, action journal and runner admission written,
	// execution not started.
	PlanAdmitted = "plan.dispatch.admitted"
	// PlanExecutionReturned: the runner answered, nothing about the answer is
	// stored yet.
	PlanExecutionReturned = "plan.dispatch.returned"
	// PlanToolExecuted: a tool body returned, its result is not stored yet.
	PlanToolExecuted = "plan.tool.executed"
	// PlanToolCompleted: a tool call's result is stored.
	PlanToolCompleted = "plan.tool.completed"
)

var handler atomic.Pointer[func(name, detail string)]

// Set installs h for the rest of the process. Tests only.
func Set(h func(name, detail string)) {
	if h == nil {
		handler.Store(nil)
		return
	}
	handler.Store(&h)
}

// Hit reports that execution reached the named point. detail identifies the
// subject, usually a tool name.
func Hit(name, detail string) {
	if h := handler.Load(); h != nil {
		(*h)(name, detail)
	}
}
