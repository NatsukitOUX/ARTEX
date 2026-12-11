-- A live pilot task (plan live pilot mode) may make exactly one HTTP GET, to
-- the one synthetic target its owner approved when preparing it. The model's
-- prompt says so, but a prompt is not a control. This table is the control:
-- it marks the task as a pilot, records the approved target, and holds the
-- single claim that a sandbox dispatch must take before anything is reserved
-- with the runner. The claim is taken once and never released, whatever became
-- of the execution, so an interrupted GET is not followed by another.

CREATE TABLE IF NOT EXISTS chatgpt_plan_pilot_tasks (
 task_id BIGINT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 target_url TEXT NOT NULL CHECK (target_url ~ '^http://' AND length(target_url) BETWEEN 8 AND 512),
 target_ip INET NOT NULL CHECK (masklen(target_ip) IN (32, 128)),
 prepared_by TEXT NOT NULL CHECK (prepared_by <> ''),
 prepared_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 get_claimed_at TIMESTAMPTZ,
 get_intent_id BIGINT,
 get_tool_use_id TEXT,
 get_request_digest TEXT CHECK (get_request_digest ~ '^[0-9a-f]{64}$'),
 CHECK ((get_claimed_at IS NULL AND get_intent_id IS NULL AND get_tool_use_id IS NULL AND get_request_digest IS NULL)
     OR (get_claimed_at IS NOT NULL AND get_intent_id > 0 AND get_tool_use_id <> '' AND get_request_digest IS NOT NULL))
);

-- The target never changes; the claim goes from empty to taken once; the row
-- stays while its task exists.
CREATE OR REPLACE FUNCTION guard_plan_pilot_task() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' THEN
  IF NEW.task_id <> OLD.task_id OR NEW.target_url <> OLD.target_url OR NEW.target_ip <> OLD.target_ip
     OR NEW.prepared_by <> OLD.prepared_by OR NEW.prepared_at <> OLD.prepared_at THEN
   RAISE EXCEPTION 'the approved target of a pilot task does not change';
  END IF;
  IF OLD.get_claimed_at IS NOT NULL OR NEW.get_claimed_at IS NULL THEN
   RAISE EXCEPTION 'the single GET of a pilot task is claimed once and never released';
  END IF;
  RETURN NEW;
 END IF;
 IF EXISTS(SELECT 1 FROM tasks WHERE id=OLD.task_id) THEN
  RAISE EXCEPTION 'a pilot task record is kept while its task exists';
 END IF;
 RETURN OLD;
END $$;
DROP TRIGGER IF EXISTS plan_pilot_task_guard ON chatgpt_plan_pilot_tasks;
CREATE TRIGGER plan_pilot_task_guard BEFORE UPDATE OR DELETE ON chatgpt_plan_pilot_tasks
FOR EACH ROW EXECUTE FUNCTION guard_plan_pilot_task();

-- No execution of a pilot task is admitted unless it is the claimed one: the
-- same intent and the same request digest. This holds for every panel process
-- and every admission path (first dispatch, resume, operator retry), whatever
-- mode the process runs in.
CREATE OR REPLACE FUNCTION guard_plan_pilot_admission() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 p chatgpt_plan_pilot_tasks%ROWTYPE;
BEGIN
 SELECT * INTO p FROM chatgpt_plan_pilot_tasks WHERE task_id=NEW.task_id;
 IF NOT FOUND THEN
  RETURN NEW;
 END IF;
 IF p.get_claimed_at IS NULL OR p.get_intent_id <> NEW.intent_id OR p.get_request_digest <> NEW.request_digest THEN
  RAISE EXCEPTION 'a pilot task admits only the one execution that holds its GET claim';
 END IF;
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plan_pilot_admission_guard ON chatgpt_plan_runner_admissions;
CREATE TRIGGER plan_pilot_admission_guard BEFORE INSERT ON chatgpt_plan_runner_admissions
FOR EACH ROW EXECUTE FUNCTION guard_plan_pilot_admission();
