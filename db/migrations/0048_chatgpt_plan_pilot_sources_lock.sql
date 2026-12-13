-- Migration 0047 refuses a source task for a pilot task, and a pilot record
-- for a task that has a source task. Each check reads the other table, and
-- two concurrent transactions do not see each other's uncommitted row: one
-- could insert the relation while the other inserted the pilot record, and
-- both would commit.
--
-- Both checks now take a row lock on the task first. The second transaction
-- waits for the first to end and then reads again (every statement of a
-- trigger function under READ COMMITTED, the isolation level ARTEX uses, has
-- its own snapshot), so it sees the committed row and is refused; after a
-- rollback it proceeds. FOR NO KEY UPDATE conflicts with itself and not with
-- the key-share locks that foreign-key checks of unrelated inserts take, so
-- other writes that reference the task are not held up.
--
-- Only the task that would become, or is, the reader is locked: relations of
-- ordinary tasks to the same source do not wait for each other.

CREATE OR REPLACE FUNCTION guard_plan_pilot_has_no_sources() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM 1 FROM tasks WHERE id=NEW.task_id FOR NO KEY UPDATE;
 IF TG_TABLE_NAME = 'task_relations' THEN
  IF EXISTS(SELECT 1 FROM chatgpt_plan_pilot_tasks WHERE task_id=NEW.task_id) THEN
   RAISE EXCEPTION 'a pilot task has no source tasks';
  END IF;
 ELSIF EXISTS(SELECT 1 FROM task_relations WHERE task_id=NEW.task_id) THEN
  RAISE EXCEPTION 'a task with source tasks is not made a pilot task';
 END IF;
 RETURN NEW;
END $$;
