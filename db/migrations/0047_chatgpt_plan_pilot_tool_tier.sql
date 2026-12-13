-- A live pilot task has a tool tier, fixed when it is prepared. Tier 0 is the
-- pilot as it has always been: add_intent for the planner and the single
-- approved GET for the worker. Tier 1 adds read-only tools over the task's
-- own records (graph, facts, findings, and the captured traffic of the task's
-- own executions). No tier adds a way to act on a target.
--
-- Rows that exist are tier 0. The tier is stored here, not in a process, so a
-- restarted panel offers a task exactly what it was prepared with.

ALTER TABLE chatgpt_plan_pilot_tasks
 ADD COLUMN IF NOT EXISTS tool_tier SMALLINT NOT NULL DEFAULT 0 CHECK (tool_tier BETWEEN 0 AND 1);

-- The tier never changes. The guard of migration 0044 lets one update through
-- (the claim of the single GET), so this is a guard of its own.
CREATE OR REPLACE FUNCTION guard_plan_pilot_tool_tier() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.tool_tier IS DISTINCT FROM OLD.tool_tier THEN
  RAISE EXCEPTION 'the tool tier of a pilot task does not change';
 END IF;
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plan_pilot_tool_tier_guard ON chatgpt_plan_pilot_tasks;
CREATE TRIGGER plan_pilot_tool_tier_guard BEFORE UPDATE ON chatgpt_plan_pilot_tasks
FOR EACH ROW EXECUTE FUNCTION guard_plan_pilot_tool_tier();

-- ARTEX's read tools also return the records of a task's direct source tasks
-- (task_relations). A pilot task has none, and must never get one: the read
-- tools of tier 1 would then send another task's records to the model. A task
-- that already has a source is not made a pilot, and a pilot is not given one.
CREATE OR REPLACE FUNCTION guard_plan_pilot_has_no_sources() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME = 'task_relations' THEN
  IF EXISTS(SELECT 1 FROM chatgpt_plan_pilot_tasks WHERE task_id=NEW.task_id) THEN
   RAISE EXCEPTION 'a pilot task has no source tasks';
  END IF;
 ELSIF EXISTS(SELECT 1 FROM task_relations WHERE task_id=NEW.task_id) THEN
  RAISE EXCEPTION 'a task with source tasks is not made a pilot task';
 END IF;
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plan_pilot_no_sources_guard ON task_relations;
CREATE TRIGGER plan_pilot_no_sources_guard BEFORE INSERT OR UPDATE ON task_relations
FOR EACH ROW EXECUTE FUNCTION guard_plan_pilot_has_no_sources();
DROP TRIGGER IF EXISTS plan_pilot_no_sources_on_create ON chatgpt_plan_pilot_tasks;
CREATE TRIGGER plan_pilot_no_sources_on_create BEFORE INSERT ON chatgpt_plan_pilot_tasks
FOR EACH ROW EXECUTE FUNCTION guard_plan_pilot_has_no_sources();
