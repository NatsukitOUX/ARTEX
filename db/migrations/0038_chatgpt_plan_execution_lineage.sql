-- Execution-specific capture lineage for guarded ChatGPT Plan tasks.
--
-- Task -> consent (task_identity) -> intent -> tool call + approval
-- (action_calls) -> action journal (sandbox_dispatches) -> runner execution
-- (runner_admissions + execution_sessions) -> authenticated capture and HTTP
-- exchange (execution_captures) -> finding -> evidence binding.
--
-- Every row here is written by the panel from values it obtained from its own
-- database or from the authenticated runner. None is derived from model
-- arguments, worker output, HTTP headers or timestamps. Rows are immutable and
-- disappear only with their parent. A missing or inconsistent edge keeps the
-- migration 0037 verification gate closed.

-- The exact model tool call that requested the action, and the human approval
-- that released it. Both ids are read from the trusted tool context and from
-- intercept_pending; the row is refused unless exactly one matching human
-- approval exists.
CREATE TABLE IF NOT EXISTS chatgpt_plan_action_calls (
 task_id BIGINT NOT NULL,
 intent_id BIGINT NOT NULL,
 tool_use_id TEXT NOT NULL CHECK (length(tool_use_id) BETWEEN 1 AND 256),
 tool_name TEXT NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 256),
 input_digest TEXT NOT NULL,
 approval_id BIGINT NOT NULL UNIQUE,
 approver TEXT NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY (task_id, intent_id),
 UNIQUE (task_id, tool_use_id),
 FOREIGN KEY (task_id, intent_id) REFERENCES chatgpt_plan_sandbox_dispatches(task_id, intent_id) ON DELETE CASCADE
);

-- The runner's statement that the execution ran in an execution-exclusive
-- proxy session (fresh worker, fresh proxy, exclusive task lock) and that the
-- session was sealed by a graceful proxy stop before its capability was revoked.
CREATE TABLE IF NOT EXISTS chatgpt_plan_execution_sessions (
 execution_id UUID PRIMARY KEY REFERENCES chatgpt_plan_runner_admissions(execution_id) ON DELETE CASCADE,
 task_id BIGINT NOT NULL,
 intent_id BIGINT NOT NULL,
 worker_id TEXT NOT NULL CHECK (worker_id <> ''),
 proxy_id TEXT NOT NULL CHECK (proxy_id <> ''),
 exclusive BOOLEAN NOT NULL,
 sealed BOOLEAN NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 UNIQUE (task_id, intent_id)
);

-- One row per exchange delivered through an execution-exclusive proxy session.
-- execution_id is the value the authenticated runner resolved the proxy's
-- capability to at delivery; task_id and intent_id are copied from the
-- admission, never from the delivery.
CREATE TABLE IF NOT EXISTS chatgpt_plan_execution_captures (
 exchange_id TEXT PRIMARY KEY CHECK (exchange_id ~ '^scoped-[0-9a-f]{32}$'),
 execution_id UUID NOT NULL REFERENCES chatgpt_plan_runner_admissions(execution_id) ON DELETE CASCADE,
 task_id BIGINT NOT NULL,
 intent_id BIGINT NOT NULL,
 payload_digest TEXT NOT NULL CHECK (payload_digest ~ '^[0-9a-f]{64}$'),
 complete BOOLEAN NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_execution_captures_execution
 ON chatgpt_plan_execution_captures(execution_id);

DROP TRIGGER IF EXISTS plan_action_call_no_update ON chatgpt_plan_action_calls;
CREATE TRIGGER plan_action_call_no_update BEFORE UPDATE ON chatgpt_plan_action_calls
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();
DROP TRIGGER IF EXISTS plan_execution_session_no_update ON chatgpt_plan_execution_sessions;
CREATE TRIGGER plan_execution_session_no_update BEFORE UPDATE ON chatgpt_plan_execution_sessions
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();
DROP TRIGGER IF EXISTS plan_execution_capture_no_update ON chatgpt_plan_execution_captures;
CREATE TRIGGER plan_execution_capture_no_update BEFORE UPDATE ON chatgpt_plan_execution_captures
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();

-- Lineage rows leave only through the cascade from their parent.
CREATE OR REPLACE FUNCTION reject_plan_lineage_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='chatgpt_plan_action_calls' THEN
  IF EXISTS(SELECT 1 FROM chatgpt_plan_sandbox_dispatches WHERE task_id=OLD.task_id AND intent_id=OLD.intent_id) THEN
   RAISE EXCEPTION 'guarded Plan lineage records are immutable';
  END IF;
 ELSIF EXISTS(SELECT 1 FROM chatgpt_plan_runner_admissions WHERE execution_id=OLD.execution_id) THEN
  RAISE EXCEPTION 'guarded Plan lineage records are immutable';
 END IF;
 RETURN OLD;
END
$$;
DROP TRIGGER IF EXISTS plan_action_call_no_delete ON chatgpt_plan_action_calls;
CREATE TRIGGER plan_action_call_no_delete BEFORE DELETE ON chatgpt_plan_action_calls
FOR EACH ROW EXECUTE FUNCTION reject_plan_lineage_delete();
DROP TRIGGER IF EXISTS plan_execution_session_no_delete ON chatgpt_plan_execution_sessions;
CREATE TRIGGER plan_execution_session_no_delete BEFORE DELETE ON chatgpt_plan_execution_sessions
FOR EACH ROW EXECUTE FUNCTION reject_plan_lineage_delete();
DROP TRIGGER IF EXISTS plan_execution_capture_no_delete ON chatgpt_plan_execution_captures;
CREATE TRIGGER plan_execution_capture_no_delete BEFORE DELETE ON chatgpt_plan_execution_captures
FOR EACH ROW EXECUTE FUNCTION reject_plan_lineage_delete();

-- The verifier. A finding has complete lineage only when it has at least one
-- evidence binding and EVERY binding resolves, through one consistent
-- (task, intent, execution), to every edge listed at the top of this file.
CREATE OR REPLACE FUNCTION chatgpt_plan_finding_lineage_complete(fid BIGINT)
RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM finding_traffic_bindings b WHERE b.finding_id=fid)
 AND NOT EXISTS(
  SELECT 1 FROM finding_traffic_bindings b
  JOIN traffic_evidence_snapshots s ON s.id=b.snapshot_id
  WHERE b.finding_id=fid AND NOT EXISTS(
   SELECT 1
   FROM findings f
   JOIN tasks t ON t.id=f.task_id
   JOIN exploration_nodes fn ON fn.id=f.node_id AND fn.exploration_id=t.exploration_id
   JOIN chatgpt_plan_execution_captures c ON c.exchange_id=s.source_traffic_id AND c.task_id=f.task_id AND c.complete
   JOIN chatgpt_plan_runner_admissions a ON a.execution_id=c.execution_id AND a.task_id=c.task_id AND a.intent_id=c.intent_id
   JOIN chatgpt_plan_execution_sessions es ON es.execution_id=c.execution_id AND es.task_id=c.task_id AND es.intent_id=c.intent_id
    AND es.exclusive AND es.sealed
   JOIN chatgpt_plan_sandbox_dispatches j ON j.task_id=c.task_id AND j.intent_id=c.intent_id
   JOIN exploration_nodes n ON n.id=c.intent_id AND n.exploration_id=t.exploration_id AND n.kind='intent'
   JOIN chatgpt_plan_task_identity i ON i.task_id=c.task_id AND i.run_id=a.run_id AND i.actor_subject=a.actor_subject
    AND i.account_id=a.account_id AND i.profile_id=a.profile_id AND i.model=a.model
   JOIN chatgpt_plan_action_calls ac ON ac.task_id=c.task_id AND ac.intent_id=c.intent_id
   JOIN intercept_pending p ON p.id=ac.approval_id AND p.task_id=c.task_id::text AND p.status='allowed'
    AND p.decided_by='human' AND p.tool_name=ac.tool_name
    AND p.audit->>'correlation'='exact' AND p.audit->>'tool_use_id'=ac.tool_use_id
    AND p.audit->>'input_digest'=ac.input_digest
   WHERE f.id=fid
    AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds h WHERE h.finding_id=f.id AND h.original_task_id<>f.task_id)
  )
 )
$$;

-- Migration 0037 rejected every guarded verification. It now rejects every
-- guarded verification whose lineage the verifier cannot establish.
CREATE OR REPLACE FUNCTION reject_incomplete_plan_verification()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE guarded BOOLEAN;
BEGIN
 guarded := chatgpt_plan_task_is_guarded(NEW.task_id);
 IF guarded THEN
  INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
  VALUES(NEW.id,NEW.task_id) ON CONFLICT DO NOTHING;
 ELSIF TG_OP='UPDATE' AND OLD.task_id IS DISTINCT FROM NEW.task_id
  AND chatgpt_plan_task_is_guarded(OLD.task_id) THEN
  INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
  VALUES(NEW.id,OLD.task_id) ON CONFLICT DO NOTHING;
 END IF;
 IF NEW.verification_status='verified' AND (
  guarded OR EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds WHERE finding_id=NEW.id)
 ) AND NOT chatgpt_plan_finding_lineage_complete(NEW.id) THEN
  RAISE EXCEPTION 'guarded Plan execution provenance is incomplete; verification blocked';
 END IF;
 RETURN NEW;
END
$$;

-- A verified guarded finding must not keep that state when its evidence
-- bindings change to a set the verifier no longer accepts.
CREATE OR REPLACE FUNCTION recheck_plan_finding_lineage()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE fid BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN fid := OLD.finding_id; ELSE fid := NEW.finding_id; END IF;
 UPDATE findings SET verification_status='blocked',
  verification_note='guarded Plan execution provenance is incomplete; verification blocked'
 WHERE id=fid AND verification_status='verified'
  AND (chatgpt_plan_task_is_guarded(task_id) OR EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds WHERE finding_id=fid))
  AND NOT chatgpt_plan_finding_lineage_complete(fid);
 RETURN NULL;
END
$$;
DROP TRIGGER IF EXISTS plan_finding_binding_lineage ON finding_traffic_bindings;
CREATE TRIGGER plan_finding_binding_lineage AFTER INSERT OR UPDATE OR DELETE ON finding_traffic_bindings
FOR EACH ROW EXECUTE FUNCTION recheck_plan_finding_lineage();

-- Deleting a task cascades its lineage away while its findings stay behind
-- (task_id SET NULL). A finding verified through that lineage can no longer be
-- re-checked, so it is returned to blocked before the task row goes. Without
-- this the SET NULL update of a verified finding would be rejected by the gate
-- and the task could not be deleted.
CREATE OR REPLACE FUNCTION hold_plan_findings_before_task_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF chatgpt_plan_task_is_guarded(OLD.id) THEN
  INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
  SELECT id,task_id FROM findings WHERE task_id=OLD.id
  ON CONFLICT DO NOTHING;
  UPDATE findings SET verification_status='blocked',
   verification_note='guarded Plan task deleted; execution lineage is no longer available'
  WHERE task_id=OLD.id AND verification_status='verified';
 END IF;
 RETURN OLD;
END
$$;
