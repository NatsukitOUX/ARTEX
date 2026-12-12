import { statusMeta, taskCompletionNote, taskStatusKey } from "./status.ts";
import assert from "node:assert/strict";
import test from "node:test";

// The task status shown to the operator separates a finished workflow from a
// verified goal, and both from a held task. The server decides; the UI only
// maps what it is given and never upgrades a plain "done".
test("a finished workflow is not shown as a verified completion", () => {
  const workflow = { status: "done", completion: "workflow_complete" };
  const verified = { status: "done", completion: "goals_verified" };
  assert.equal(taskStatusKey(workflow), "done_workflow");
  assert.equal(taskStatusKey(verified), "done_verified");
  assert.notEqual(statusMeta("task", taskStatusKey(workflow)).label, statusMeta("task", taskStatusKey(verified)).label);
  assert.notEqual(statusMeta("task", taskStatusKey(workflow)).tone, "green");
  assert.equal(statusMeta("task", taskStatusKey(verified)).tone, "green");
  assert.match(statusMeta("task", "done_workflow").label, /unverified/i);
  assert.match(taskCompletionNote(workflow), /no security goal was verified/i);
});

test("a held task is shown as held, whatever its plain status", () => {
  for (const status of ["created", "running", "paused"]) {
    assert.equal(taskStatusKey({ status, completion: "held" }), "held");
  }
  assert.equal(statusMeta("task", "held").tone, "red");
  assert.ok(taskCompletionNote({ completion: "held" }));
});

test("without a completion state the plain status is shown", () => {
  for (const status of ["created", "running", "paused", "done", "failed", "timeout"]) {
    assert.equal(taskStatusKey({ status }), status);
    assert.equal(taskStatusKey({ status, completion: "" }), status);
    assert.equal(taskCompletionNote({ status }), "");
  }
  // An unknown value from a newer server falls back to the plain status.
  assert.equal(taskStatusKey({ status: "done", completion: "something_new" }), "done");
});
