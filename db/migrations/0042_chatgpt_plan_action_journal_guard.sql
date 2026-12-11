-- The action journal (chatgpt_plan_sandbox_dispatches) records that a guarded
-- sandbox dispatch may have reached its target. Until now it was append-only
-- by convention: no code changed or removed a row, but deleting the intent
-- node of a dispatched action (a graph edit) removed the row, and with it the
-- runner admission and the execution lineage, through the foreign-key cascade.
-- The database now refuses both. A row goes only with its task: when the task
-- is deleted, or when an archived task is purged.
CREATE OR REPLACE FUNCTION guard_plan_sandbox_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' THEN
  RAISE EXCEPTION 'the guarded action journal is append-only';
 END IF;
 IF EXISTS(SELECT 1 FROM tasks WHERE id=OLD.task_id AND archived_at IS NULL) THEN
  RAISE EXCEPTION 'the guarded action journal is kept while its task exists';
 END IF;
 RETURN OLD;
END;
$$;
DROP TRIGGER IF EXISTS plan_sandbox_dispatch_guard ON chatgpt_plan_sandbox_dispatches;
CREATE TRIGGER plan_sandbox_dispatch_guard BEFORE UPDATE OR DELETE ON chatgpt_plan_sandbox_dispatches
FOR EACH ROW EXECUTE FUNCTION guard_plan_sandbox_dispatch();
