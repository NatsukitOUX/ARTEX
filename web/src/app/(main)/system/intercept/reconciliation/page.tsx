"use client";

import * as React from "react";
import { Button } from "@/components/ui/button";
import { apiFetch } from "@/lib/api-fetch";
import { budgetRequest, callKind, callKindLabel, consentKind, consentLabel, consentRequest, errorText, receiptText, resumeRequest, retryRequest, taskSummary, type OperatorTask, type RecoveryCall, type RecoveryView } from "@/lib/plan-recovery";

type Assessment = { actor: string; outcome: string; justification: string; decided_at: string };
type Action = { intent_id: number; first_dispatched_at: string; execution_state: string; assessment: Assessment | null };
type Review = { task_id: number; actions: Action[]; task_approvals: unknown[]; task_findings: unknown[]; task_evidence: unknown; runner_receipts: unknown; blocked_reason: string };

async function request<T>(path: string, body?: object): Promise<T> {
  const response = await apiFetch(path, body ? {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body),
  } : undefined);
  const data: unknown = await response.json().catch(() => null);
  if (!response.ok) throw new Error(errorText(response.status, data));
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
      <p>This permanent assessment does not authorize a retry or verify a finding. An assessment of completed blocks retry.</p>
      <Button disabled={busy || !justification.trim()} onClick={submit}>Record assessment</Button>
    </>}
    {error && <p role="alert">{error}</p>}
  </section>;
}

function RecoveryCallCard({ taskID, call, reload }: { taskID: number; call: RecoveryCall; reload: () => Promise<void> }) {
  const kind = callKind(call);
  const [justification, setJustification] = React.useState("");
  const [acknowledged, setAcknowledged] = React.useState(false);
  const [consent, setConsent] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState("");
  const body = retryRequest(call, { justification, acknowledged, consent });
  async function submit() {
    if (!body) return;
    setBusy(true); setError("");
    try { await request(`/chatgpt-plan/tasks/${taskID}/recovery/retry`, body); }
    catch (e) {
      // A refused decision is not carried over to what is shown next: the
      // operator reviews the refreshed records and decides again.
      setError(e instanceof Error ? e.message : "Unable to record the retry decision");
      setAcknowledged(false); setConsent(false);
    }
    finally { setBusy(false); await reload(); }
  }
  const evidence = call.evidence;
  return <section className="space-y-2 rounded border p-4" data-call-kind={kind}>
    <h3 className="font-semibold">{call.tool} · {call.tool_use_id}{call.retry_of_attempt ? ` · re-issued by retry attempt ${call.retry_of_attempt}` : ""}</h3>
    <p><strong>{callKindLabel[kind]}</strong></p>
    <p>Call state: {call.call_state}{call.class ? ` · recovery classification: ${call.class}` : ""}{call.intent_id ? ` · intent ${call.intent_id}` : ""}</p>
    {call.reason && <p className="whitespace-pre-wrap">Recorded: {call.reason}</p>}
    {call.class_reason && <p className="whitespace-pre-wrap">Classification: {call.class_reason}</p>}
    <p>Runner receipt: {receiptText(call)}</p>
    {evidence && <p>Evidence: capture session {evidence.session_recorded ? "recorded" : "not recorded"}{evidence.session_recorded ? ` (${evidence.exclusive ? "exclusive" : "not exclusive"}, ${evidence.sealed ? "sealed" : "not sealed"})` : ""} · {evidence.captures} captured exchange(s), {evidence.complete_captures} complete</p>}
    {call.assessment && <p className="whitespace-pre-wrap">Operator assessment: {call.assessment.outcome} — {call.assessment.actor}, {call.assessment.decided_at}: {call.assessment.justification}</p>}
    <details><summary>Arguments</summary><pre className="overflow-auto whitespace-pre-wrap">{call.input}</pre></details>
    {call.retry?.attempt && <p>Retry attempt {call.retry.attempt.id} authorized by {call.retry.attempt.actor} at {call.retry.attempt.authorized_at}; new intent {call.retry.attempt.retry_intent_id}, {call.retry.attempt.execution_id ? `execution ${call.retry.attempt.execution_id}` : "not yet admitted"}. This original execution is never started again.</p>}
    {kind === "blocked" && (call.retry?.blocked_reasons ?? []).map((reason) => <p key={reason} className="whitespace-pre-wrap">Retry blocked: {reason}</p>)}
    {kind === "retry_decision" && <div className="space-y-2 border-t pt-3">
      <p>The runner started this action and no completion was recorded. The target may already have received it. A retry creates a new, linked attempt; it does not run until you make a separate resume decision and a human approves the re-issued call.</p>
      <label className="block">Justification and evidence checked
        <textarea className="mt-1 block w-full rounded border p-2" maxLength={3000} value={justification} onChange={(e) => setJustification(e.target.value)} disabled={busy} />
      </label>
      <label className="block"><input type="checkbox" className="mr-2" checked={acknowledged} onChange={(e) => setAcknowledged(e.target.checked)} disabled={busy} />I acknowledge that retrying may cause the external effect a second time.</label>
      <label className="block"><input type="checkbox" className="mr-2" checked={consent} onChange={(e) => setConsent(e.target.checked)} disabled={busy} />I consent to this retry under my current login session and the task&apos;s recorded scope.</label>
      <Button variant="destructive" disabled={busy || !body} onClick={submit}>Authorize retry as a new attempt</Button>
    </div>}
    {error && <p role="alert">{error}</p>}
  </section>;
}

function Consent({ view, reload }: { view: RecoveryView; reload: () => Promise<void> }) {
  const kind = consentKind(view);
  const [justification, setJustification] = React.useState("");
  const [consent, setConsent] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState("");
  const body = consentRequest(view, { justification, consent });
  const renewable = view.consent_renewable === true && (kind === "expired" || kind === "other_session");
  async function renew() {
    if (!body) return;
    setBusy(true); setError("");
    try { await request(`/chatgpt-plan/tasks/${view.task_id}/recovery/consent`, body); setJustification(""); setConsent(false); }
    catch (e) { setError(e instanceof Error ? e.message : "Unable to renew consent"); }
    finally { setBusy(false); await reload(); }
  }
  const renewals = view.consent_renewals ?? [];
  return <div className="space-y-2 rounded border p-4" data-consent={kind}>
    <h3 className="font-semibold">Consent</h3>
    <p><strong>{consentLabel[kind]}</strong>{view.consent?.expires_at && kind !== "revoked" ? ` · ${kind === "current" ? "expires" : "expiry"} ${view.consent.expires_at}` : ""}</p>
    {renewable && <>
      <p>Renewing consent changes only its expiry and login session. It does not resume the task, release a hold, run or retry anything, or change which account, model, scope or execution the task is bound to.</p>
      <label className="block">Justification
        <textarea className="mt-1 block w-full rounded border p-2" maxLength={3000} value={justification} onChange={(e) => setJustification(e.target.value)} disabled={busy} />
      </label>
      <label className="block"><input type="checkbox" className="mr-2" checked={consent} onChange={(e) => setConsent(e.target.checked)} disabled={busy} />I consent again to this task under my current login session and its recorded scope.</label>
      <Button disabled={busy || !body} onClick={renew}>Renew consent</Button>
    </>}
    {error && <p role="alert">{error}</p>}
    {renewals.length > 0 && <details><summary>Consent renewals ({renewals.length})</summary>
      <ul>{renewals.map((r) => <li key={r.id} className="whitespace-pre-wrap">{r.renewed_at} · {r.actor_subject} · until {r.expires_at} — {r.justification}</li>)}</ul>
    </details>}
  </div>;
}

function ModelBudget({ view, reload }: { view: RecoveryView; reload: () => Promise<void> }) {
  const usage = view.model_usage;
  const [add, setAdd] = React.useState("");
  const [justification, setJustification] = React.useState("");
  const [consent, setConsent] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState("");
  if (!usage) return null;
  const body = budgetRequest(view, { add, justification, consent });
  async function extend() {
    if (!body) return;
    setBusy(true); setError("");
    try { await request(`/chatgpt-plan/tasks/${view.task_id}/recovery/budget`, body); setAdd(""); setJustification(""); }
    catch (e) { setError(e instanceof Error ? e.message : "Unable to extend the budget"); }
    finally { setConsent(false); setBusy(false); await reload(); }
  }
  return <div className="space-y-2 rounded border p-4" data-model-budget={usage.exhausted ? "exhausted" : "available"}>
    <h3 className="font-semibold">Model requests</h3>
    <p><strong>{usage.requests} of {usage.limit} used</strong>{usage.exhausted ? " · budget used: the model is not asked again until the budget is extended" : ""} · {usage.input_tokens} input and {usage.output_tokens} output tokens reported{usage.failed > 0 ? ` · ${usage.failed} failed` : ""}{usage.extensions > 0 ? ` · extended ${usage.extensions} time(s)` : ""}</p>
    {view.live_tool_tier !== undefined && <p data-live-tool-tier={view.live_tool_tier}>Tool tier {view.live_tool_tier}: {view.live_tool_tier === 0 ? "one intent and the single approved GET" : "the single approved GET, and read-only tools over this task's own records"}. Fixed when the task was prepared.</p>}
    {view.live_capture?.missing && <p role="alert" data-live-capture="missing"><strong>Capture fault:</strong> this task&apos;s approved request ran and no exchange was captured for it. The run has no captured evidence; this is a fault of the installation, not a result.</p>}
    {view.live_capture && !view.live_capture.missing && view.live_capture.executed && <p data-live-capture="captured">Captured evidence: {view.live_capture.exchanges} exchange(s), {view.live_capture.complete} stored completely.</p>}
    {view.held && <>
      <p>Extending the budget allows more model requests and nothing else. It does not resume the task, release a hold, or approve, run or retry any action.</p>
      <label className="block">Additional requests (1 to 1000)
        <input className="mt-1 block rounded border p-2" inputMode="numeric" value={add} onChange={(e) => setAdd(e.target.value)} disabled={busy} />
      </label>
      <label className="block">Justification
        <textarea className="mt-1 block w-full rounded border p-2" maxLength={1900} value={justification} onChange={(e) => setJustification(e.target.value)} disabled={busy} />
      </label>
      <label className="block"><input type="checkbox" className="mr-2" checked={consent} onChange={(e) => setConsent(e.target.checked)} disabled={busy} />I allow this task that many more requests to my ChatGPT plan.</label>
      <Button disabled={busy || !body} onClick={extend}>Extend budget</Button>
    </>}
    {error && <p role="alert">{error}</p>}
  </div>;
}

function Recovery({ view, pendingApprovals, reload }: { view: RecoveryView; pendingApprovals: number; reload: () => Promise<void> }) {
  const [justification, setJustification] = React.useState("");
  const [phrase, setPhrase] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState("");
  const body = resumeRequest(view, justification, phrase);
  async function resume() {
    if (!body) return;
    setBusy(true); setError("");
    try { await request(`/chatgpt-plan/tasks/${view.task_id}/recovery/resume`, body); setJustification(""); setPhrase(""); }
    catch (e) { setError(e instanceof Error ? e.message : "Unable to resume"); }
    finally { setBusy(false); await reload(); }
  }
  const calls = view.calls ?? [];
  return <section className="space-y-3">
    <h2 className="font-semibold">Guarded recovery</h2>
    <p>Task is {view.paused ? "paused" : "not paused in this panel process"}, {view.held ? "held for recovery" : "not held"}; owned by {view.owner.replace("_", " ")}.</p>
    {pendingApprovals > 0 && <p data-pending-approvals={pendingApprovals}>{pendingApprovals} tool call(s) of this task wait for human approval. A resumed or retried call does not run until it is approved on the <a className="underline" href="/system/intercept/approvals/">approvals page</a>.</p>}
    <Consent view={view} reload={reload} />
    <ModelBudget view={view} reload={reload} />
    {calls.length === 0 && <p>No suspended or uncertain tool call is recorded.</p>}
    {calls.map((call) => <RecoveryCallCard key={`${call.response_id}:${call.tool_use_id}`} taskID={view.task_id} call={call} reload={reload} />)}
    <div className="space-y-2 rounded border p-4">
      <h3 className="font-semibold">Safe resume</h3>
      <p>Resume continues only calls that provably never started and answers calls that provably completed. It never runs an action whose outcome is uncertain, and it is refused while one is unresolved.</p>
      {(view.resume_blocked ?? []).map((reason) => <p key={reason} className="whitespace-pre-wrap">Resume blocked: {reason}</p>)}
      <label className="block">Justification
        <textarea className="mt-1 block w-full rounded border p-2" maxLength={3000} value={justification} onChange={(e) => setJustification(e.target.value)} disabled={busy || !view.resume_available} />
      </label>
      {view.live_resume_confirmation && <label className="block" data-live-resume>This is a live task: resuming it allows further model requests to OpenAI on the connected ChatGPT plan, within the task&apos;s remaining budget. To confirm, type: <code>{view.live_resume_confirmation}</code>
        <input className="mt-1 block w-full rounded border p-2" autoComplete="off" value={phrase} onChange={(e) => setPhrase(e.target.value)} disabled={busy || !view.resume_available} />
      </label>}
      <Button disabled={busy || !body} onClick={resume}>Resume guarded task</Button>
      {error && <p role="alert">{error}</p>}
    </div>
    <details><summary>Operator decisions ({(view.operator_decisions ?? []).length})</summary>
      <ul>{(view.operator_decisions ?? []).map((d) => <li key={d.id} className="whitespace-pre-wrap">{d.decided_at} · {d.actor} · {d.decision} · {d.outcome} — {d.justification}{d.detail ? ` (${d.detail})` : ""}</li>)}</ul>
    </details>
    <details><summary>Recovery blocks and resume claims</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify({ recovery_blocks: view.recovery_blocks, claims: view.claims, retry_attempts: view.retry_attempts }, null, 2)}</pre></details>
  </section>;
}

function TaskList({ tasks, error, busy, open, refresh }: { tasks: OperatorTask[] | null; error: string; busy: boolean; open: (id: number) => void; refresh: () => void }) {
  const waiting = (tasks ?? []).filter((task) => task.needs_decision);
  const others = (tasks ?? []).filter((task) => !task.needs_decision);
  const row = (task: OperatorTask) => <li key={task.task_id} className="flex flex-wrap items-center gap-3" data-needs-decision={task.needs_decision}>
    <Button variant="outline" size="sm" disabled={busy} onClick={() => open(task.task_id)}>Review task {task.task_id}</Button>
    <span>{task.name} · {task.status} · {taskSummary(task)}</span>
  </li>;
  return <section className="space-y-2 rounded border p-4" data-task-list>
    <div className="flex items-center gap-3">
      <h2 className="font-semibold">Your guarded tasks</h2>
      <Button variant="outline" size="sm" disabled={busy} onClick={refresh}>Refresh list</Button>
    </div>
    {error && <p role="alert">{error}</p>}
    {tasks && tasks.length === 0 && <p>You own no guarded ChatGPT Plan task.</p>}
    {waiting.length > 0 && <><p>Waiting for a decision ({waiting.length})</p><ul className="space-y-1">{waiting.map(row)}</ul></>}
    {others.length > 0 && <details><summary>Nothing waiting ({others.length})</summary><ul className="mt-2 space-y-1">{others.map(row)}</ul></details>}
  </section>;
}

type UsageDay = { day: string; account_id: number; route: string; requests: number; completed: number; failed: number; unfinished: number; retries: number; tasks: number; input_tokens: number; output_tokens: number };
type Usage = {
  live_mode: boolean; automatic_live_retries: number;
  ledger: { days: UsageDay[] | null; today: { day: string; accounts: Record<string, number> | null; system: number } };
  limits?: { task_requests: number; account_daily_requests: number; system_daily_requests: number; active_tasks_per_account: number };
  remaining_today?: { accounts: Record<string, number> | null; system: number };
};

// PlanUsage shows the request ledger and ARTEX's own limits. It reads only;
// nothing here sends a model request or changes a limit.
function PlanUsage() {
  const [usage, setUsage] = React.useState<Usage | null>(null);
  const [error, setError] = React.useState("");
  const load = React.useCallback(async () => {
    setError("");
    try { setUsage(await request<Usage>("/chatgpt-plan/usage?days=7")); }
    catch (e) { setUsage(null); setError(e instanceof Error ? e.message : "Unable to read the usage ledger"); }
  }, []);
  React.useEffect(() => { void load(); }, [load]);
  const days = usage?.ledger.days ?? [];
  return <details className="rounded border p-4">
    <summary className="cursor-pointer font-semibold">ChatGPT Plan model request usage</summary>
    <div className="mt-3 space-y-2">
      {error && <p role="alert">{error}</p>}
      {usage && <>
        {usage.limits
          ? <p>ARTEX limits (its own, not those of a ChatGPT subscription): {usage.limits.task_requests} requests per task, {usage.limits.account_daily_requests} per account per UTC day, {usage.limits.system_daily_requests} system-wide per UTC day, {usage.limits.active_tasks_per_account} active task per account. Automatic live retries: {usage.automatic_live_retries}.</p>
          : <p>Live mode is off: no request is sent to the plan route, and the daily limits apply to live requests only.</p>}
        <p>Today ({usage.ledger.today.day}, UTC): {usage.ledger.today.system} live request(s) system-wide{usage.remaining_today ? `, ${usage.remaining_today.system} remaining` : ""}.
          {Object.entries(usage.ledger.today.accounts ?? {}).map(([account, used]) => ` Account ${account}: ${used} used${usage.remaining_today?.accounts?.[account] !== undefined ? `, ${usage.remaining_today.accounts[account]} remaining` : ""}.`)}</p>
        {days.length === 0 ? <p>No model request is recorded for the last 7 days.</p> : <table className="w-full text-left text-sm">
          <thead><tr><th>Day</th><th>Account</th><th>Route</th><th>Requests</th><th>Failed</th><th>Retries</th><th>Tasks</th><th>Tokens in / out</th></tr></thead>
          <tbody>{days.map((d) => <tr key={`${d.day}:${d.account_id}:${d.route}`}>
            <td>{d.day}</td><td>{d.account_id}</td><td>{d.route}</td><td>{d.requests}</td><td>{d.failed}</td><td>{d.retries}</td><td>{d.tasks}</td><td>{d.input_tokens} / {d.output_tokens}</td>
          </tr>)}</tbody>
        </table>}
      </>}
      <Button variant="outline" onClick={() => void load()}>Refresh usage</Button>
    </div>
  </details>;
}

export default function ReconciliationPage() {
  const [task, setTask] = React.useState("");
  const [review, setReview] = React.useState<Review | null>(null);
  const [recovery, setRecovery] = React.useState<RecoveryView | null>(null);
  const [error, setError] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [tasks, setTasks] = React.useState<OperatorTask[] | null>(null);
  const [listError, setListError] = React.useState("");
  const loadList = React.useCallback(async () => {
    setListError("");
    try { setTasks((await request<{ tasks: OperatorTask[] | null }>("/chatgpt-plan/recovery/tasks")).tasks ?? []); }
    catch (e) { setTasks(null); setListError(e instanceof Error ? e.message : "Unable to list tasks"); }
  }, []);
  React.useEffect(() => { void loadList(); }, [loadList]);
  // refresh keeps the task on screen while its records are read again, so the
  // outcome of a decision (a refusal above all) stays next to what it concerned.
  // If the records cannot be read, nothing stale is left to decide on.
  const load = async (id: string, refresh = false) => {
    setBusy(true); setError("");
    if (!refresh) { setReview(null); setRecovery(null); }
    try {
      const nextReview = await request<Review>(`/chatgpt-plan/tasks/${encodeURIComponent(id)}/actions`);
      const nextRecovery = await request<RecoveryView>(`/chatgpt-plan/tasks/${encodeURIComponent(id)}/recovery`);
      setReview(nextReview); setRecovery(nextRecovery);
    }
    catch (e) { setReview(null); setRecovery(null); setError(e instanceof Error ? e.message : "Unable to load task"); }
    finally { setBusy(false); }
    void loadList();
  };
  return <main className="space-y-4 p-6">
    <h1 className="text-xl font-semibold">Guarded action review</h1>
    <p>Review an interrupted ChatGPT Plan task. Execution stays blocked while its outcome is uncertain. Resuming and retrying are separate, explicit decisions; nothing is retried automatically.</p>
    <form className="flex gap-3" onSubmit={(e) => { e.preventDefault(); void load(task); }}>
      <label>Task ID <input className="rounded border p-2" inputMode="numeric" value={task} onChange={(e) => setTask(e.target.value)} /></label>
      <Button disabled={busy || !/^[1-9]\d*$/.test(task)}>Load task</Button>
    </form>
    <TaskList tasks={tasks} error={listError} busy={busy} open={(id) => { setTask(String(id)); void load(String(id)); }} refresh={() => void loadList()} />
    <PlanUsage />
    {error && <p role="alert">{error}</p>}
    {review && <>
      <h2 className="font-semibold">Task {review.task_id}</h2>
      <p>{review.blocked_reason}</p>
      {recovery && <Recovery view={recovery} pendingApprovals={(tasks ?? []).find((t) => t.task_id === review.task_id)?.pending_approvals ?? 0} reload={() => load(String(review.task_id), true)} />}
      {review.actions.length === 0 && <p>No sandbox dispatch was recorded. Any persisted approval remains a separate decision.</p>}
      {review.actions.map((action) => <ActionAssessment key={`${review.task_id}:${action.intent_id}`} taskID={review.task_id} action={action} reload={() => load(String(review.task_id), true)} />)}
      <p>The records below belong to this task. ARTEX has not established which execution produced each exchange.</p>
      <p>Runner receipts distinguish reserved, started (uncertain), completed commands, and cancelled before execution. Command completion alone does not prove an external effect or authorize retry.</p>
      <details><summary>Durable runner receipts</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify(review.runner_receipts, null, 2)}</pre></details>
      <details><summary>Tool calls and approval decisions</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify(review.task_approvals, null, 2)}</pre></details>
      <details><summary>Findings and evidence bindings (first 100 findings)</summary><pre className="overflow-auto whitespace-pre-wrap">{JSON.stringify({ findings: review.task_findings, evidence: review.task_evidence }, null, 2)}</pre></details>
    </>}
  </main>;
}
