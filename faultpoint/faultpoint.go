// Package faultpoint names the places where a harness may stop the process.
//
// Production code calls Hit at a boundary; nothing happens unless a handler is
// installed. Tests install one with Set. The shipped panel installs one only
// in plan validation mode (server.PlanValidationFromEnv), which is switched on
// by the process environment at start and by nothing else: no flag, file,
// setting or request can install a handler in a running process.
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

// Install is Set for the panel's plan validation mode.
func Install(h func(name, detail string)) { Set(h) }

// Known reports whether name is one of the declared faultpoints.
func Known(name string) bool {
	switch name {
	case PlanBeforeApproval, PlanApprovalPending, PlanAdmitted, PlanExecutionReturned, PlanToolExecuted, PlanToolCompleted:
		return true
	}
	return false
}
