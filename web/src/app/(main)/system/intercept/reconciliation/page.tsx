"use client";

import * as React from "react";
import { Button } from "@/components/ui/button";
import { apiFetch } from "@/lib/api-fetch";

type Assessment = { actor: string; outcome: string; justification: string; decided_at: string };
type Action = { intent_id: number; first_dispatched_at: string; execution_state: string; assessment: Assessment | null };
type Review = { task_id: number; actions: Action[]; task_approvals: unknown[]; task_findings: unknown[]; task_evidence: unknown; runner_receipts: unknown; blocked_reason: string };

async function request<T>(path: string, body?: object): Promise<T> {
  const response = await apiFetch(path, body ? {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
  } : undefined);
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
  return data as T;
}

function ActionAssessment({ taskID, action, reload }: { taskID: number; action: Action; reload: () => Promise<void> }) {
  const [outcome, setOutcome] = React.useState("uncertain");
  const [justification, setJustification] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState("");
  async function submit() {
    setBusy(true); setError("");
    try {
      await request(`/chatgpt-plan/tasks/${taskID}/actions/${action.intent_id}/assessment`, { outcome, justification });
      await reload();
    } catch (e) { setError(e instanceof Error ? e.message : "Unable to record assessment"); }
    finally { setBusy(false); }
  }
  return <section className="space-y-3 rounded border p-4">
    <h2 className="font-semibold">Intent {action.intent_id} — execution blocked</h2>
    <p>Dispatch recorded: {action.first_dispatched_at}. Runner outcome: {action.execution_state}.</p>
    {action.assessment ? <div>
      <p>Operator assessment: {action.assessment.outcome}</p>
      <p>{action.assessment.actor} · {action.assessment.decided_at}</p>
      <p className="whitespace-pre-wrap">{action.assessment.justification}</p>
    </div> : <>
      <label className="block">Observed outcome
        <select className="ml-3 rounded border p-2" value={outcome} onChange={(e) => setOutcome(e.target.value)} disabled={busy}>
          <option value="uncertain">Uncertain</option>
          <option value="confirmed_completed">Confirmed completed</option>
          <option value="confirmed_not_executed">Confirmed not executed</option>
        </select>
      </label>
      <label className="block">Justification and evidence checked
        <textarea className="mt-1 block w-full rounded border p-2" maxLength={3000} value={justification} onChange={(e) => setJustification(e.target.value)} disabled={busy} />
      </label>
      <p>This permanent assessment does not authorize a retry or verify a finding.</p>
      <Button disabled={busy || !justification.trim()} onClick={submit}>Record assessment</Button>
    </>}
    {error && <p role="alert">{error}</p>}
  </section>;
}

export default function ReconciliationPage() {
  const [task, setTask] = React.useState("");
  const [review, setReview] = React.useState<Review | null>(null);
  const [error, setError] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const load = async (id: string) => {
    setBusy(true); setError(""); setReview(null);
    try { setReview(await request<Review>(`/chatgpt-plan/tasks/${encodeURIComponent(id)}/actions`)); }
    catch (e) { setError(e instanceof Error ? e.message : "Unable to load task"); }
    finally { setBusy(false); }
  };
  return <main className="space-y-4 p-6">
    <h1 className="text-xl font-semibold">Guarded action review</h1>
    <p>Review an interrupted ChatGPT Plan task. Execution stays blocked while its outcome is uncertain. Retries are currently unavailable.</p>
    <form className="flex gap-3" onSubmit={(e) => { e.preventDefault(); void load(task); }}>
      <label>Task ID <input className="rounded border p-2" inputMode="numeric" value={task} onChange={(e) => setTask(e.target.value)} /></label>
      <Button disabled={busy || !/^[1-9]\d*$/.test(task)}>Load task</Button>
    </form>
    {error && <p role="alert">{error}</p>}
    {review && <>
      <h2 className="font-semibold">Task {review.task_id}</h2>
      <p>{review.blocked_reason}</p>
      {review.actions.length === 0 && <p>No sandbox dispatch was recorded. Any persisted approval remains a separate decision.</p>}
      {review.actions.map((action) => <ActionAssessment key={`${review.task_id}:${action.intent_id}`} taskID={review.task_id} action={action} reload={() => load(String(review.task_id))} />)}
      <p>The records below belong to this task. ARTEX has not established which execution produced each exchange.</p>
      <p>Runner receipts distinguish reserved, started (uncertain), completed commands, and cancelled before execution. Command completion alone does not prove an external effect or authorize retry.</p>
      <details><summary>Durable runner receipts</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify(review.runner_receipts, null, 2)}</pre></details>
      <details><summary>Tool calls and approval decisions</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify(review.task_approvals, null, 2)}</pre></details>
      <details><summary>Findings and evidence bindings (first 100 findings)</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify({ findings: review.task_findings, evidence: review.task_evidence }, null, 2)}</pre></details>
    </>}
  </main>;
}
