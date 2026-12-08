-- A guarded local authorization may be bound once to a disposable ARTEX task.
-- Unbound rows remain for earlier standalone compatibility fixtures; task-engine
-- admission uses ResolveChatGPTPlanTaskRun, which rejects them.
ALTER TABLE chatgpt_plan_run_authorizations
    ADD COLUMN IF NOT EXISTS task_id BIGINT REFERENCES tasks(id) ON DELETE CASCADE;
CREATE UNIQUE INDEX IF NOT EXISTS idx_chatgpt_plan_run_authorizations_task
    ON chatgpt_plan_run_authorizations(task_id) WHERE task_id IS NOT NULL;
