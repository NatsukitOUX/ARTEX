import { budgetRequest, callKind, consentKind, consentRequest, errorText, resumeRequest, retryRequest, taskSummary } from "./plan-recovery.ts";
import assert from "node:assert/strict";
import test from "node:test";

const eligible = {
  response_id: 7, tool_use_id: "call_1", decision: "retry_decision",
  retry: { eligible: true, blocked_reasons: [], review_digest: "d".repeat(64) },
};
const complete = { justification: " target log shows no request ", acknowledged: true, consent: true };

test("a retry decision is built only from a complete operator decision", () => {
  assert.deepEqual(retryRequest(eligible, complete), {
    decision: "retry", response_id: 7, tool_use_id: "call_1", justification: "target log shows no request",
    acknowledge_duplicate_effect: true, consent: true, review_digest: "d".repeat(64),
  });
  assert.equal(retryRequest(eligible, { ...complete, acknowledged: false }), null);
  assert.equal(retryRequest(eligible, { ...complete, consent: false }), null);
  assert.equal(retryRequest(eligible, { ...complete, justification: "   " }), null);
});

test("retry is never offered when the panel did not offer it", () => {
  const cases = [
    { ...eligible, decision: "blocked" },
    { ...eligible, decision: "safe_resume" },
    { ...eligible, decision: "superseded" },
    { ...eligible, decision: "something_new" },
    { ...eligible, retry: { ...eligible.retry, eligible: false } },
    { ...eligible, retry: { ...eligible.retry, review_digest: "" } },
    { ...eligible, retry: { ...eligible.retry, attempt: { id: 1 } } },
    { ...eligible, retry: undefined },
  ];
  for (const call of cases) assert.equal(retryRequest(call, complete), null, JSON.stringify(call));
  assert.equal(callKind({ decision: "something_new" }), "blocked");
  assert.equal(callKind({ decision: "retry_decision" }), "blocked");
  assert.equal(callKind({ decision: "safe_resume" }), "safe_resume");
  assert.equal(callKind(eligible), "retry_decision");
});

test("resume needs the panel's offer and a justification, and is not a retry", () => {
  assert.deepEqual(resumeRequest({ resume_available: true }, " checked "), { decision: "resume", justification: "checked" });
  assert.equal(resumeRequest({ resume_available: false }, "checked"), null);
  assert.equal(resumeRequest({ resume_available: true }, ""), null);
});

test("a live task is resumed only with its phrase typed exactly", () => {
  const live = { resume_available: true, live_resume_confirmation: "send live model requests for task 7" };
  assert.equal(resumeRequest(live, "checked"), null);
  assert.equal(resumeRequest(live, "checked", "send live model requests for task 8"), null);
  assert.equal(resumeRequest(live, "checked", "SEND LIVE MODEL REQUESTS FOR TASK 7"), null);
  assert.deepEqual(resumeRequest(live, "checked", " send live model requests for task 7 "),
    { decision: "resume", justification: "checked", confirm: "send live model requests for task 7" });
  assert.equal(resumeRequest({ ...live, resume_available: false }, "checked", live.live_resume_confirmation), null);
  assert.equal(resumeRequest(live, " ", live.live_resume_confirmation), null);
});

test("consent renewal is built only when the panel allows it and the operator consents", () => {
  const form = { justification: " held overnight ", consent: true };
  const expired = { consent: { state: "expired", expires_at: "x" }, consent_renewable: true };
  assert.deepEqual(consentRequest(expired, form), { consent: true, justification: "held overnight" });
  assert.deepEqual(consentRequest({ ...expired, consent: { state: "other_session", expires_at: "x" } }, form), { consent: true, justification: "held overnight" });
  assert.equal(consentRequest(expired, { ...form, consent: false }), null);
  assert.equal(consentRequest(expired, { ...form, justification: "  " }), null);
  assert.equal(consentRequest({ ...expired, consent_renewable: false }, form), null);
  assert.equal(consentRequest({ consent: expired.consent }, form), null);
  assert.equal(consentRequest({ consent: { state: "revoked", expires_at: "x" }, consent_renewable: true }, form), null);
  assert.equal(consentRequest({ consent: { state: "something_new", expires_at: "x" }, consent_renewable: true }, form), null);
  assert.equal(consentRequest({ consent_renewable: true }, form), null);
  assert.equal(consentKind({}), "unknown");
  assert.equal(consentKind({ consent: { state: "valid", expires_at: "x" } }), "unknown");
  assert.equal(consentKind({ consent: { state: "current", expires_at: "x" } }), "current");
});

test("a refusal is shown in the panel's words", () => {
  assert.equal(errorText(403, { error: "Forbidden" }), "Forbidden");
  assert.equal(errorText(409, { outcome: "refused", detail: "stale review" }), "refused: stale review");
  assert.equal(errorText(409, { detail: "blocked by scope" }), "blocked by scope");
  assert.equal(errorText(502, null), "HTTP 502");
  assert.equal(errorText(500, { error: 7 }), "HTTP 500");
});

test("the task list says why a task is listed", () => {
  const quiet = { task_id: 1, name: "t", status: "done", held: false, consent: "current", uncertain_calls: 0, suspended_calls: 0, pending_approvals: 0, recovery_blocks: 0, created_at: "x", needs_decision: false };
  assert.equal(taskSummary(quiet), "nothing waiting");
  assert.equal(taskSummary({ ...quiet, held: true, uncertain_calls: 1, pending_approvals: 2, consent: "other_session" }),
    "held for recovery · 1 action(s) of uncertain outcome · 2 approval(s) pending · consent other session");
  assert.equal(taskSummary({ ...quiet, suspended_calls: 3, consent: "expired" }), "3 suspended call(s) · consent expired");
});

test("a budget extension needs current consent, a number in range, a justification and consent", () => {
  const current = { consent: { state: "current", expires_at: "x" }, consent_renewable: true };
  const good = { add: "20", justification: " finish ", consent: true };
  assert.deepEqual(budgetRequest(current, good), { consent: true, add_requests: 20, justification: "finish" });
  for (const add of ["", "0", "-1", "1001", "1e2", "20.5", "abc", "00020000"]) assert.equal(budgetRequest(current, { ...good, add }), null, add);
  assert.equal(budgetRequest(current, { ...good, justification: "  " }), null);
  assert.equal(budgetRequest(current, { ...good, consent: false }), null);
  for (const state of ["expired", "other_session", "revoked", "weird"]) assert.equal(budgetRequest({ ...current, consent: { state, expires_at: "x" } }, good), null, state);
});
