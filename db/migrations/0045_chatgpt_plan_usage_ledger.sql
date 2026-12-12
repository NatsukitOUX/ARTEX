-- Phase 20C: a durable usage ledger for guarded ChatGPT Plan model requests,
-- and a content-free record of what each live response looked like.
--
-- chatgpt_plan_model_requests counts requests against a task's budget and is
-- deleted with its task. The ledger is the owner's record of what was asked
-- of the plan: one row per request, written in the same transaction as the
-- reservation, kept when the task is deleted, and never changed except to
-- record once how the request ended. The per-account and system-wide daily
-- limits are counted from it, so deleting a task does not give requests back.

CREATE TABLE IF NOT EXISTS chatgpt_plan_usage_ledger (
 id BIGSERIAL PRIMARY KEY,
 request_id BIGINT NOT NULL UNIQUE,
 task_id BIGINT NOT NULL,
 account_id BIGINT NOT NULL,
 actor_subject TEXT NOT NULL,
 model TEXT NOT NULL,
 -- live: sent to the ChatGPT plan endpoint. mock: a loopback or test provider.
 route TEXT NOT NULL CHECK (route IN ('live','mock')),
 session_id TEXT NOT NULL DEFAULT '',
 -- 1 for a request, 2.. for an automatic retry of it after a temporary failure.
 attempt INT NOT NULL DEFAULT 1 CHECK (attempt BETWEEN 1 AND 16),
 -- The UTC day the request was reserved on; the day the daily limits count.
 usage_day DATE NOT NULL,
 state TEXT NOT NULL DEFAULT 'sent' CHECK (state IN ('sent','completed','failed')),
 -- A fixed classification of the failure, never upstream text.
 failure_kind TEXT NOT NULL DEFAULT '' CHECK (failure_kind ~ '^[a-z_]{0,48}$'),
 input_tokens BIGINT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
 output_tokens BIGINT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
 requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_usage_ledger_day ON chatgpt_plan_usage_ledger(usage_day, route, account_id);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_usage_ledger_task ON chatgpt_plan_usage_ledger(task_id, id);

CREATE OR REPLACE FUNCTION guard_plan_usage_ledger() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'DELETE' THEN
  RAISE EXCEPTION 'the ChatGPT Plan usage ledger is not deleted from';
 END IF;
 IF OLD.state <> 'sent' OR NEW.state = 'sent' OR NEW.id <> OLD.id OR NEW.request_id <> OLD.request_id
    OR NEW.task_id <> OLD.task_id OR NEW.account_id <> OLD.account_id OR NEW.actor_subject <> OLD.actor_subject
    OR NEW.model <> OLD.model OR NEW.route <> OLD.route OR NEW.session_id <> OLD.session_id
    OR NEW.attempt <> OLD.attempt OR NEW.usage_day <> OLD.usage_day OR NEW.requested_at <> OLD.requested_at THEN
  RAISE EXCEPTION 'a usage ledger row is finished once and not otherwise changed';
 END IF;
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plan_usage_ledger_guard ON chatgpt_plan_usage_ledger;
CREATE TRIGGER plan_usage_ledger_guard BEFORE UPDATE OR DELETE ON chatgpt_plan_usage_ledger
FOR EACH ROW EXECUTE FUNCTION guard_plan_usage_ledger();

-- Requests made before the ledger existed are entered from the records that
-- still exist. Nothing existing is changed. A request of a pilot task went to
-- the live endpoint; every other guarded request went to a loopback provider.
INSERT INTO chatgpt_plan_usage_ledger(request_id,task_id,account_id,actor_subject,model,route,session_id,usage_day,state,input_tokens,output_tokens,requested_at,finished_at)
SELECT r.id, r.task_id, i.account_id, i.actor_subject, i.model,
       CASE WHEN EXISTS(SELECT 1 FROM chatgpt_plan_pilot_tasks p WHERE p.task_id=r.task_id) THEN 'live' ELSE 'mock' END,
       r.session_id, (r.requested_at AT TIME ZONE 'UTC')::date, r.state, r.input_tokens, r.output_tokens, r.requested_at, r.finished_at
FROM chatgpt_plan_model_requests r JOIN chatgpt_plan_task_identity i ON i.task_id=r.task_id
ON CONFLICT (request_id) DO NOTHING;

-- What a live response looked like, without any of its content: the HTTP
-- status, how the exchange ended, and the sequence of stream event types with
-- their counts and sizes. No header, body text, argument, token or id.
CREATE TABLE IF NOT EXISTS chatgpt_plan_response_shapes (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL,
 account_id BIGINT NOT NULL,
 model TEXT NOT NULL,
 http_status INT NOT NULL CHECK (http_status BETWEEN 0 AND 999),
 outcome TEXT NOT NULL CHECK (outcome IN ('completed','rejected','failed')),
 label TEXT NOT NULL DEFAULT '' CHECK (label ~ '^[a-z0-9_.:-]{0,96}$'),
 event_count INT NOT NULL DEFAULT 0 CHECK (event_count >= 0),
 total_bytes BIGINT NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
 events JSONB NOT NULL DEFAULT '[]'::jsonb,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_response_shapes_task ON chatgpt_plan_response_shapes(task_id, id);
CREATE OR REPLACE FUNCTION reject_plan_response_shape_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'response shape records are append-only';
END;
$$;
DROP TRIGGER IF EXISTS plan_response_shape_no_update ON chatgpt_plan_response_shapes;
CREATE TRIGGER plan_response_shape_no_update BEFORE UPDATE ON chatgpt_plan_response_shapes
FOR EACH ROW EXECUTE FUNCTION reject_plan_response_shape_update();
