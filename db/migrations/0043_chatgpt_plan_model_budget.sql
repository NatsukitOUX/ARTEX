-- A guarded ChatGPT Plan task draws on a subscription, not on a metered API
-- key, so nothing outside ARTEX stops a task that keeps asking the model.
-- Every model request of a guarded task is counted here before it is sent,
-- and refused once the task's budget is used.

-- The budget a task was created with. One row, never changed.
CREATE TABLE IF NOT EXISTS chatgpt_plan_model_budgets (
 task_id BIGINT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 max_requests INTEGER NOT NULL CHECK (max_requests BETWEEN 1 AND 100000),
 set_by TEXT NOT NULL CHECK (set_by <> ''),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
DROP TRIGGER IF EXISTS plan_model_budget_no_update ON chatgpt_plan_model_budgets;
CREATE TRIGGER plan_model_budget_no_update BEFORE UPDATE ON chatgpt_plan_model_budgets
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();

-- An owner's decision to allow more requests. Append-only.
CREATE TABLE IF NOT EXISTS chatgpt_plan_model_budget_extensions (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
 session_version BIGINT NOT NULL,
 added_requests INTEGER NOT NULL CHECK (added_requests BETWEEN 1 AND 1000),
 justification TEXT NOT NULL CHECK (length(btrim(justification)) BETWEEN 1 AND 2000),
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_model_budget_extensions_task ON chatgpt_plan_model_budget_extensions(task_id, id);
DROP TRIGGER IF EXISTS plan_model_budget_extension_no_update ON chatgpt_plan_model_budget_extensions;
CREATE TRIGGER plan_model_budget_extension_no_update BEFORE UPDATE ON chatgpt_plan_model_budget_extensions
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();

-- One row per model request, written before the request is sent. A request
-- that was reserved counts against the budget whatever became of it.
CREATE TABLE IF NOT EXISTS chatgpt_plan_model_requests (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 session_id TEXT NOT NULL DEFAULT '',
 instance UUID NOT NULL,
 state TEXT NOT NULL DEFAULT 'sent' CHECK (state IN ('sent','completed','failed')),
 input_tokens BIGINT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
 output_tokens BIGINT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
 requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_model_requests_task ON chatgpt_plan_model_requests(task_id, id);

-- A request row is finished once (sent -> completed or failed) and is kept
-- while its task exists.
CREATE OR REPLACE FUNCTION guard_plan_model_request() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' THEN
  IF OLD.state <> 'sent' OR NEW.state = 'sent' OR NEW.id <> OLD.id OR NEW.task_id <> OLD.task_id
     OR NEW.session_id <> OLD.session_id OR NEW.instance <> OLD.instance OR NEW.requested_at <> OLD.requested_at THEN
   RAISE EXCEPTION 'a guarded model request record is finished once and not otherwise changed';
  END IF;
  RETURN NEW;
 END IF;
 IF EXISTS(SELECT 1 FROM tasks WHERE id=OLD.task_id) THEN
  RAISE EXCEPTION 'guarded model request records are kept while their task exists';
 END IF;
 RETURN OLD;
END;
$$;
DROP TRIGGER IF EXISTS plan_model_request_guard ON chatgpt_plan_model_requests;
CREATE TRIGGER plan_model_request_guard BEFORE UPDATE OR DELETE ON chatgpt_plan_model_requests
FOR EACH ROW EXECUTE FUNCTION guard_plan_model_request();
