// Operator recovery of an interrupted guarded ChatGPT Plan task. The panel
// decides everything; this module only shapes what the operator sees and
// refuses to build a decision the operator has not fully made.

export type RunnerReceipt = { id: string; state: string; request_digest?: string; updated_at?: string };
export type ExecutionEvidence = { session_recorded: boolean; exclusive: boolean; sealed: boolean; captures: number; complete_captures: number; exchanges: string[] | null };
export type RetryAttempt = {
  id: number; original_execution_id: string; original_receipt_state: string; original_intent_id: number;
  retry_intent_id: number; retry_tool_use_id: string; actor: string; justification: string;
  authorized_at: string; expires_at: string; execution_id?: string; retry_call_state: string;
};
export type RetryView = { eligible: boolean; blocked_reasons: string[] | null; review_digest?: string; attempt?: RetryAttempt };
export type RecoveryCall = {
  response_id: number; response_state: string; session_id: string; tool_use_id: string; tool: string; input: string;
  intent_id?: number; call_state: string; reason?: string; dispatched: boolean; retry_of_attempt?: number;
  execution_id?: string; runner_receipt?: RunnerReceipt; runner_receipt_error?: string; evidence?: ExecutionEvidence;
  assessment?: { actor: string; outcome: string; justification: string; decided_at: string };
  class?: string; class_reason?: string; decision: string; retry?: RetryView;
};
export type OperatorDecision = { id: number; actor: string; decision: string; justification: string; outcome: string; detail: string; tool_use_id?: string; attempt_id?: number; decided_at: string };
export type RecoveryView = {
  task_id: number; paused: boolean; held: boolean; owner: string; resume_available: boolean; resume_blocked: string[] | null;
  // Set for a live task: resuming allows further live model requests, so the
  // decision must carry this phrase, typed by the operator.
  live_resume_confirmation?: string;
  // Set for a live pilot task: the tool tier it was prepared with (read only).
  live_tool_tier?: number;
  // Set for a live pilot task: whether its single request ran and what was
  // captured for it. missing: it ran and nothing was captured.
  live_capture?: { claimed: boolean; executed: boolean; exchanges: number; complete: number; missing: boolean };
  calls: RecoveryCall[] | null; retry_attempts: RetryAttempt[] | null;
  recovery_blocks: { classification: string; reason: string; recorded_at: string; tool_use_id?: string }[] | null;
  claims: { actor: string; kind: string; outcome: string; detail: string; claimed_at: string }[] | null;
  operator_decisions: OperatorDecision[] | null;
  consent?: { state: string; expires_at: string };
  consent_renewable?: boolean;
  model_usage?: ModelUsage;
  consent_renewals?: { id: number; actor_subject: string; justification: string; previous_expires_at: string; expires_at: string; renewed_at: string }[] | null;
};

export type CallKind = "safe_resume" | "retry_decision" | "superseded" | "blocked" | "none";

// callKind never upgrades what the panel said: anything unrecognised is blocked.
export function callKind(call: Pick<RecoveryCall, "decision" | "retry">): CallKind {
  const decision: string = call.decision;
  if (decision === "safe_resume" || decision === "superseded" || decision === "none") return decision;
  if (decision === "retry_decision" && call.retry?.eligible && call.retry.review_digest && !call.retry.attempt) return "retry_decision";
  return "blocked";
}

export const callKindLabel: Record<CallKind, string> = {
  safe_resume: "Safe to resume — never started, or completed with a recorded result",
  retry_decision: "Outcome uncertain — a retry needs your explicit decision",
  superseded: "Outcome uncertain — superseded by a retry attempt; never runs again",
  blocked: "Blocked — the records do not support resume or retry",
  none: "No decision available while the task is running",
};

export type RetryForm = { justification: string; acknowledged: boolean; consent: boolean };

// retryRequest returns the body of a retry decision, or null while the
// operator has not reviewed, acknowledged, consented and justified it.
export function retryRequest(call: RecoveryCall, form: RetryForm): object | null {
  if (callKind(call) !== "retry_decision") return null;
  const justification = form.justification.trim();
  if (!justification || !form.acknowledged || !form.consent) return null;
  return {
    decision: "retry", response_id: call.response_id, tool_use_id: call.tool_use_id, justification,
    acknowledge_duplicate_effect: true, consent: true, review_digest: call.retry?.review_digest,
  };
}

// A live task is resumed only with its confirmation phrase typed exactly; the
// phrase is never filled in for the operator.
export function resumeRequest(view: Pick<RecoveryView, "resume_available" | "live_resume_confirmation">, justification: string, typed = ""): object | null {
  const why = justification.trim();
  if (!view.resume_available || !why) return null;
  const phrase = view.live_resume_confirmation;
  if (!phrase) return { decision: "resume", justification: why };
  if (typed.trim() !== phrase) return null;
  return { decision: "resume", justification: why, confirm: phrase };
}

export function receiptText(call: Pick<RecoveryCall, "runner_receipt" | "runner_receipt_error" | "execution_id">): string {
  if (call.runner_receipt) return `${call.runner_receipt.state} (execution ${call.runner_receipt.id})`;
  if (call.runner_receipt_error) return `unavailable — ${call.runner_receipt_error}`;
  if (call.execution_id) return `none for execution ${call.execution_id}`;
  return "no execution was admitted";
}

export type ConsentKind = "current" | "expired" | "other_session" | "revoked" | "unknown";

// consentKind never reads an unrecognised or missing state as current.
export function consentKind(view: Pick<RecoveryView, "consent">): ConsentKind {
  const state: string | undefined = view.consent?.state;
  if (state === "current" || state === "expired" || state === "other_session" || state === "revoked") return state;
  return "unknown";
}

export const consentLabel: Record<ConsentKind, string> = {
  current: "Consent is current for this login session",
  expired: "Consent has expired — nothing can resume or retry until you consent again",
  other_session: "Consent was given under an earlier login session — this session must consent again",
  revoked: "Consent was revoked — it cannot be renewed and this task cannot continue",
  unknown: "The panel did not report the consent state",
};

// consentRequest returns the body of a consent renewal, or null while the
// panel does not allow one or the operator has not consented and justified it.
export function consentRequest(view: Pick<RecoveryView, "consent" | "consent_renewable">, form: { justification: string; consent: boolean }): object | null {
  const kind = consentKind(view);
  if (view.consent_renewable !== true || kind === "revoked" || kind === "unknown") return null;
  const justification = form.justification.trim();
  if (!justification || !form.consent) return null;
  return { consent: true, justification };
}

// errorText is what a refused request shows: the panel's own words.
export function errorText(status: number, data: unknown): string {
  const body = (typeof data === "object" && data !== null ? data : {}) as { error?: unknown; detail?: unknown; outcome?: unknown };
  if (typeof body.error === "string" && body.error) return body.error;
  if (typeof body.detail === "string" && body.detail) return typeof body.outcome === "string" && body.outcome ? `${body.outcome}: ${body.detail}` : body.detail;
  return `HTTP ${status}`;
}

export type OperatorTask = {
  task_id: number; name: string; status: string; held: boolean; consent: string;
  uncertain_calls: number; suspended_calls: number; pending_approvals: number; recovery_blocks: number;
  created_at: string; needs_decision: boolean;
};

// taskSummary says why a task is in the list. It reports the panel's counts;
// it does not decide what may be done, which the task's recovery view does.
export function taskSummary(task: OperatorTask): string {
  const parts: string[] = [];
  if (task.held) parts.push("held for recovery");
  if (task.uncertain_calls > 0) parts.push(`${task.uncertain_calls} action(s) of uncertain outcome`);
  if (task.suspended_calls > 0) parts.push(`${task.suspended_calls} suspended call(s)`);
  if (task.pending_approvals > 0) parts.push(`${task.pending_approvals} approval(s) pending`);
  if (task.consent !== "current") parts.push(`consent ${task.consent.replace("_", " ")}`);
  return parts.length > 0 ? parts.join(" · ") : "nothing waiting";
}

export type ModelUsage = { requests: number; limit: number; extensions: number; failed: number; unfinished: number; input_tokens: number; output_tokens: number; exhausted: boolean };

// budgetRequest returns the body of a budget extension, or null while the
// form is not a valid, consented request. The panel decides whether it is
// accepted; consent must be current there.
export function budgetRequest(view: Pick<RecoveryView, "consent" | "consent_renewable">, form: { add: string; justification: string; consent: boolean }): object | null {
  if (consentKind(view) !== "current") return null;
  const justification = form.justification.trim();
  if (!/^[0-9]{1,4}$/.test(form.add.trim())) return null;
  const add = Number(form.add.trim());
  if (add < 1 || add > 1000 || !justification || !form.consent) return null;
  return { consent: true, add_requests: add, justification };
}
