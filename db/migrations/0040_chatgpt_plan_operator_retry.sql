-- Operator retry of an uncertain guarded action, and the audit trail of
-- operator resume and retry decisions.
--
-- An uncertain tool call is terminal and stays exactly as recovery left it: its
-- row, its action-journal row, its runner admission, its runner receipt, its
-- captures and its approval are never changed here. A retry is a NEW attempt:
-- a new intent that carries the original call's tool and arguments unchanged
-- under a new tool-use id. Because it is a new intent it gets its own journal
-- row, its own human approval, its own runner reservation and execution id,
-- and its own capture session, through the same gates as any guarded action.
-- This table is the link between the two.
--
-- Nothing here grants permission to run. Authorising a retry runs nothing and
-- releases no hold; the retried call still has to pass consent, the hold,
-- scope, a fresh human approval and runner admission when it is reached.

CREATE TABLE IF NOT EXISTS chatgpt_plan_retry_attempts (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 -- The uncertain call. One call has at most one retry attempt; a retry that
 -- itself ends uncertain is a new call and may get an attempt of its own.
 original_response_id BIGINT NOT NULL,
 original_tool_use_id TEXT NOT NULL,
 original_intent_id BIGINT NOT NULL,
 original_execution_id UUID NOT NULL REFERENCES chatgpt_plan_runner_admissions(execution_id) ON DELETE CASCADE,
 -- What the runner reported for the original execution when the retry was
 -- authorised. The retry is refused if the runner later reports otherwise.
 original_receipt_state TEXT NOT NULL CHECK (original_receipt_state IN ('started','not_executed')),
 tool_name TEXT NOT NULL CHECK (length(tool_name) BETWEEN 1 AND 256),
 input_digest TEXT NOT NULL CHECK (input_digest ~ '^[0-9a-f]{64}$'),
 -- Digest of the sandbox request the original admission was given (command,
 -- environment, limits and scope). The retry may dispatch only this request.
 request_digest TEXT NOT NULL CHECK (request_digest ~ '^[0-9a-f]{64}$'),
 -- The new attempt.
 retry_intent_id BIGINT NOT NULL UNIQUE,
 retry_response_id BIGINT NOT NULL UNIQUE REFERENCES chatgpt_plan_model_responses(id) ON DELETE CASCADE,
 retry_tool_use_id TEXT NOT NULL CHECK (length(retry_tool_use_id) BETWEEN 1 AND 256),
 -- The authenticated operator's decision.
 actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
 session_version BIGINT NOT NULL,
 run_id UUID NOT NULL,
 justification TEXT NOT NULL CHECK (length(btrim(justification)) BETWEEN 1 AND 4096),
 duplicate_effect_acknowledged BOOLEAN NOT NULL CHECK (duplicate_effect_acknowledged),
 consent BOOLEAN NOT NULL CHECK (consent),
 -- Digest of the outcome and evidence the operator was shown.
 reviewed_digest TEXT NOT NULL CHECK (reviewed_digest ~ '^[0-9a-f]{64}$'),
 authorized_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 -- The authorisation lapses if the new execution is not admitted by then.
 expires_at TIMESTAMPTZ NOT NULL,
 -- Set once, in the transaction that admits the new execution.
 execution_id UUID UNIQUE REFERENCES chatgpt_plan_runner_admissions(execution_id) ON DELETE CASCADE,
 admitted_at TIMESTAMPTZ,
 FOREIGN KEY (original_response_id, original_tool_use_id)
  REFERENCES chatgpt_plan_tool_calls(response_id, tool_use_id) ON DELETE CASCADE,
 UNIQUE (original_response_id, original_tool_use_id),
 UNIQUE (task_id, original_intent_id),
 CHECK (retry_intent_id <> original_intent_id),
 CHECK (execution_id IS NULL OR execution_id <> original_execution_id),
 CHECK ((execution_id IS NULL) = (admitted_at IS NULL))
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_retry_attempts_task ON chatgpt_plan_retry_attempts(task_id, id);

CREATE OR REPLACE FUNCTION guard_plan_retry_attempt_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.execution_id IS NOT NULL THEN
  RAISE EXCEPTION 'a retry attempt is admitted once';
 END IF;
 IF NEW.execution_id IS NULL OR NEW.admitted_at IS NULL THEN
  RAISE EXCEPTION 'a retry attempt changes only when its execution is admitted';
 END IF;
 IF (to_jsonb(NEW) - 'execution_id' - 'admitted_at') IS DISTINCT FROM (to_jsonb(OLD) - 'execution_id' - 'admitted_at') THEN
  RAISE EXCEPTION 'retry attempts are immutable';
 END IF;
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plan_retry_attempt_guard ON chatgpt_plan_retry_attempts;
CREATE TRIGGER plan_retry_attempt_guard BEFORE UPDATE ON chatgpt_plan_retry_attempts
FOR EACH ROW EXECUTE FUNCTION guard_plan_retry_attempt_update();

-- A retry attempt leaves only with its task.
CREATE OR REPLACE FUNCTION reject_plan_retry_attempt_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM tasks WHERE id=OLD.task_id) THEN
  RAISE EXCEPTION 'retry attempts are immutable';
 END IF;
 RETURN OLD;
END;
$$;
DROP TRIGGER IF EXISTS plan_retry_attempt_no_delete ON chatgpt_plan_retry_attempts;
CREATE TRIGGER plan_retry_attempt_no_delete BEFORE DELETE ON chatgpt_plan_retry_attempts
FOR EACH ROW EXECUTE FUNCTION reject_plan_retry_attempt_delete();

-- Every operator resume or retry decision, accepted or not. Append-only.
CREATE TABLE IF NOT EXISTS chatgpt_plan_operator_decisions (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
 session_version BIGINT NOT NULL,
 decision TEXT NOT NULL CHECK (decision IN ('resume','retry')),
 justification TEXT NOT NULL CHECK (length(btrim(justification)) BETWEEN 1 AND 4096),
 outcome TEXT NOT NULL CHECK (outcome IN ('accepted','blocked','refused')),
 detail TEXT NOT NULL DEFAULT '',
 response_id BIGINT,
 tool_use_id TEXT NOT NULL DEFAULT '',
 attempt_id BIGINT,
 decided_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_operator_decisions_task ON chatgpt_plan_operator_decisions(task_id, id);
DROP TRIGGER IF EXISTS plan_operator_decision_no_update ON chatgpt_plan_operator_decisions;
CREATE TRIGGER plan_operator_decision_no_update BEFORE UPDATE ON chatgpt_plan_operator_decisions
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();

-- Migration 0039 lets a stored model response close only when every tool call
-- has a recorded result. An uncertain call never gets one. Its response may now
-- also close once every such call has a retry attempt: the conversation that
-- asked for it will not continue, and the retry runs in its own. The uncertain
-- call itself is not touched.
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
   WHERE c.response_id=OLD.id AND c.state<>'completed'
   AND NOT (c.state='uncertain' AND EXISTS (SELECT 1 FROM chatgpt_plan_retry_attempts a
     WHERE a.original_response_id=c.response_id AND a.original_tool_use_id=c.tool_use_id))) THEN
  RAISE EXCEPTION 'a model response closes only when every tool call has a recorded result or a retry attempt';
 END IF;
 RETURN NEW;
END;
$$;
