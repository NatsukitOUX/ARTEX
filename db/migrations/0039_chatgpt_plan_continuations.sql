-- Durable suspended model/tool continuation for guarded ChatGPT Plan tasks.
--
-- A model response that requests tools is stored here before any approval is
-- requested and before any tool body runs. After a panel restart the stored
-- response is handed back to the agent loop instead of asking the model again,
-- so the original call, with its original tool-use id and arguments, passes the
-- same approval, scope, action-journal and runner-admission gates as before.
--
-- Nothing here grants permission. Consent is re-read from
-- chatgpt_plan_run_authorizations at every boundary; approval state stays in
-- intercept_pending (found by tool-use id); the action journal and the runner
-- admission stay in chatgpt_plan_sandbox_dispatches and
-- chatgpt_plan_runner_admissions (found by task and intent). No OAuth token,
-- capture credential or runner token is stored in these tables.

CREATE TABLE IF NOT EXISTS chatgpt_plan_model_responses (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 session_id TEXT NOT NULL CHECK (length(session_id) BETWEEN 1 AND 256),
 -- Consent reference: copied from chatgpt_plan_task_identity, never supplied
 -- by the caller.
 run_id UUID NOT NULL,
 actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
 account_id BIGINT NOT NULL,
 profile_id BIGINT NOT NULL,
 model TEXT NOT NULL,
 message JSONB NOT NULL,
 message_digest TEXT NOT NULL CHECK (message_digest ~ '^[0-9a-f]{64}$'),
 stop_reason TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open','closed')),
 -- The panel process that currently owns the response. A response whose owner
 -- is not the running process was suspended by an earlier process.
 instance UUID NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 closed_at TIMESTAMPTZ
);
-- One suspended response per conversation: a second one cannot be stored until
-- every tool call of the first has an outcome.
CREATE UNIQUE INDEX IF NOT EXISTS idx_chatgpt_plan_model_responses_open
 ON chatgpt_plan_model_responses(task_id, session_id) WHERE state='open';

CREATE TABLE IF NOT EXISTS chatgpt_plan_tool_calls (
 response_id BIGINT NOT NULL REFERENCES chatgpt_plan_model_responses(id) ON DELETE CASCADE,
 task_id BIGINT NOT NULL,
 session_id TEXT NOT NULL,
 tool_use_id TEXT NOT NULL CHECK (length(tool_use_id) BETWEEN 1 AND 256),
 ordinal INT NOT NULL,
 tool_name TEXT NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 256),
 -- The original invocation arguments exactly as the model produced them.
 input TEXT NOT NULL,
 input_digest TEXT NOT NULL CHECK (input_digest ~ '^[0-9a-f]{64}$'),
 -- received:  stored, tool body never entered.
 -- executing: tool body entered; outcome not yet recorded.
 -- completed: outcome recorded; result is what the model is told.
 -- uncertain: an external action may have happened and cannot be confirmed.
 --            Terminal: it is never run again.
 state TEXT NOT NULL DEFAULT 'received' CHECK (state IN ('received','executing','completed','uncertain')),
 intent_id BIGINT,
 -- Set in the transaction that writes the action-journal row for this call.
 dispatched BOOLEAN NOT NULL DEFAULT false,
 attempts INT NOT NULL DEFAULT 0,
 result JSONB,
 result_is_error BOOLEAN,
 reason TEXT NOT NULL DEFAULT '',
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 -- Tool-use ids are unique within one response. A provider may repeat an id in
 -- a later response, so the conversation's open response is part of every lookup.
 PRIMARY KEY (response_id, tool_use_id),
 UNIQUE (response_id, ordinal)
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_tool_calls_task ON chatgpt_plan_tool_calls(task_id, intent_id);

CREATE OR REPLACE FUNCTION guard_plan_model_response_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.id IS DISTINCT FROM OLD.id OR NEW.task_id IS DISTINCT FROM OLD.task_id
  OR NEW.session_id IS DISTINCT FROM OLD.session_id OR NEW.run_id IS DISTINCT FROM OLD.run_id
  OR NEW.actor_subject IS DISTINCT FROM OLD.actor_subject OR NEW.account_id IS DISTINCT FROM OLD.account_id
  OR NEW.profile_id IS DISTINCT FROM OLD.profile_id OR NEW.model IS DISTINCT FROM OLD.model
  OR NEW.message IS DISTINCT FROM OLD.message OR NEW.message_digest IS DISTINCT FROM OLD.message_digest
  OR NEW.stop_reason IS DISTINCT FROM OLD.stop_reason OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
  RAISE EXCEPTION 'stored model responses are immutable';
 END IF;
 IF OLD.state='closed' THEN
  RAISE EXCEPTION 'a closed model response cannot change';
 END IF;
 IF NEW.state='closed' AND EXISTS (SELECT 1 FROM chatgpt_plan_tool_calls c
   WHERE c.response_id=OLD.id AND c.state<>'completed') THEN
  RAISE EXCEPTION 'a model response closes only when every tool call has a recorded result';
 END IF;
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plan_model_response_guard ON chatgpt_plan_model_responses;
CREATE TRIGGER plan_model_response_guard BEFORE UPDATE ON chatgpt_plan_model_responses
FOR EACH ROW EXECUTE FUNCTION guard_plan_model_response_update();

CREATE OR REPLACE FUNCTION guard_plan_tool_call_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.response_id IS DISTINCT FROM OLD.response_id OR NEW.task_id IS DISTINCT FROM OLD.task_id
  OR NEW.session_id IS DISTINCT FROM OLD.session_id OR NEW.tool_use_id IS DISTINCT FROM OLD.tool_use_id
  OR NEW.ordinal IS DISTINCT FROM OLD.ordinal OR NEW.tool_name IS DISTINCT FROM OLD.tool_name
  OR NEW.input IS DISTINCT FROM OLD.input OR NEW.input_digest IS DISTINCT FROM OLD.input_digest THEN
  RAISE EXCEPTION 'tool call identity and arguments are immutable';
 END IF;
 IF OLD.state IN ('completed','uncertain') THEN
  RAISE EXCEPTION 'a tool call with a recorded outcome cannot change';
 END IF;
 IF NOT ((OLD.state='received' AND NEW.state IN ('received','executing'))
      OR (OLD.state='executing' AND NEW.state IN ('executing','completed','uncertain'))) THEN
  RAISE EXCEPTION 'invalid tool call transition % -> %', OLD.state, NEW.state;
 END IF;
 IF OLD.dispatched AND NOT NEW.dispatched THEN
  RAISE EXCEPTION 'a dispatched tool call stays dispatched';
 END IF;
 IF OLD.intent_id IS NOT NULL AND NEW.intent_id IS DISTINCT FROM OLD.intent_id THEN
  RAISE EXCEPTION 'tool call intent is immutable';
 END IF;
 IF NEW.attempts < OLD.attempts THEN
  RAISE EXCEPTION 'tool call attempts only increase';
 END IF;
 IF NEW.state='completed' AND (NEW.result IS NULL OR NEW.result_is_error IS NULL) THEN
  RAISE EXCEPTION 'a completed tool call needs its result';
 END IF;
 IF NEW.state='uncertain' AND btrim(NEW.reason)='' THEN
  RAISE EXCEPTION 'an uncertain tool call needs its reason';
 END IF;
 NEW.updated_at := now();
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plan_tool_call_guard ON chatgpt_plan_tool_calls;
CREATE TRIGGER plan_tool_call_guard BEFORE UPDATE ON chatgpt_plan_tool_calls
FOR EACH ROW EXECUTE FUNCTION guard_plan_tool_call_update();

-- Exclusive ownership of a guarded task by one panel process. Exclusion itself
-- is a PostgreSQL session advisory lock held on a dedicated connection for as
-- long as the process runs the task: when the process dies the lock is gone and
-- nothing has to expire. This table is the audit trail of who held it, on whose
-- authority, and what recovery concluded.
CREATE TABLE IF NOT EXISTS chatgpt_plan_resume_claims (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 instance UUID NOT NULL,
 backend_pid INT NOT NULL,
 actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
 session_version BIGINT NOT NULL,
 run_id UUID NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('start','resume')),
 claimed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 outcome TEXT NOT NULL DEFAULT '' CHECK (outcome IN ('','resumed','blocked')),
 detail TEXT NOT NULL DEFAULT '',
 decided_at TIMESTAMPTZ,
 released_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_resume_claims_task ON chatgpt_plan_resume_claims(task_id, id);

CREATE OR REPLACE FUNCTION guard_plan_resume_claim_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.id IS DISTINCT FROM OLD.id OR NEW.task_id IS DISTINCT FROM OLD.task_id
  OR NEW.instance IS DISTINCT FROM OLD.instance OR NEW.backend_pid IS DISTINCT FROM OLD.backend_pid
  OR NEW.actor_subject IS DISTINCT FROM OLD.actor_subject OR NEW.session_version IS DISTINCT FROM OLD.session_version
  OR NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.kind IS DISTINCT FROM OLD.kind
  OR NEW.claimed_at IS DISTINCT FROM OLD.claimed_at THEN
  RAISE EXCEPTION 'resume claims are append-only';
 END IF;
 IF OLD.outcome<>'' AND (NEW.outcome IS DISTINCT FROM OLD.outcome OR NEW.detail IS DISTINCT FROM OLD.detail
   OR NEW.decided_at IS DISTINCT FROM OLD.decided_at) THEN
  RAISE EXCEPTION 'a resume claim outcome is recorded once';
 END IF;
 IF OLD.released_at IS NOT NULL AND NEW.released_at IS DISTINCT FROM OLD.released_at THEN
  RAISE EXCEPTION 'a resume claim is released once';
 END IF;
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plan_resume_claim_guard ON chatgpt_plan_resume_claims;
CREATE TRIGGER plan_resume_claim_guard BEFORE UPDATE ON chatgpt_plan_resume_claims
FOR EACH ROW EXECUTE FUNCTION guard_plan_resume_claim_update();

-- Why a guarded task cannot continue. Written whenever recovery or a running
-- task meets an action whose outcome cannot be established. Append-only; it
-- never releases anything and nothing reads it as permission.
CREATE TABLE IF NOT EXISTS chatgpt_plan_recovery_blocks (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 intent_id BIGINT,
 tool_use_id TEXT NOT NULL DEFAULT '',
 execution_id UUID,
 classification TEXT NOT NULL CHECK (classification IN ('uncertain','contradictory','unavailable')),
 reason TEXT NOT NULL CHECK (btrim(reason) <> ''),
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_recovery_blocks_task ON chatgpt_plan_recovery_blocks(task_id, id);
DROP TRIGGER IF EXISTS plan_recovery_block_no_update ON chatgpt_plan_recovery_blocks;
CREATE TRIGGER plan_recovery_block_no_update BEFORE UPDATE ON chatgpt_plan_recovery_blocks
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();
