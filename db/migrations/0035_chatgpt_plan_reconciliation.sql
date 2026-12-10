-- Recovery before the first dispatch is also unsafe: the in-memory provider,
-- approval waiter and tool-call continuation cannot be reconstructed yet.
CREATE TABLE IF NOT EXISTS chatgpt_plan_recovery_holds (
    task_id BIGINT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    held_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- An operator assessment is evidence, never permission to replay an action.
-- Keep the original dispatch untouched. One final assessment wins atomically.
CREATE TABLE IF NOT EXISTS chatgpt_plan_action_assessments (
    task_id BIGINT NOT NULL,
    intent_id BIGINT NOT NULL,
    actor_subject TEXT NOT NULL CHECK (length(actor_subject)>0),
    session_version BIGINT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('confirmed_completed','confirmed_not_executed','uncertain')),
    justification TEXT NOT NULL CHECK (length(btrim(justification)) BETWEEN 1 AND 4096),
    decided_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id,intent_id),
    FOREIGN KEY (task_id,intent_id) REFERENCES chatgpt_plan_sandbox_dispatches(task_id,intent_id) ON DELETE CASCADE
);
CREATE OR REPLACE FUNCTION reject_plan_assessment_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'guarded action assessments are append-only';
END;
$$;
DROP TRIGGER IF EXISTS plan_assessment_no_update ON chatgpt_plan_action_assessments;
CREATE TRIGGER plan_assessment_no_update BEFORE UPDATE ON chatgpt_plan_action_assessments
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();
