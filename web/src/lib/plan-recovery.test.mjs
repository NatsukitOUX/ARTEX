import { callKind, resumeRequest, retryRequest } from "./plan-recovery.ts";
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
