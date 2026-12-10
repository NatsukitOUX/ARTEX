-- Task security classification and ownership survive account/consent deletion.
-- No FK to credentials: removing credentials must not erase the guard.
CREATE TABLE IF NOT EXISTS chatgpt_plan_task_identity (
 task_id BIGINT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 run_id UUID NOT NULL UNIQUE,
 actor_subject TEXT NOT NULL,
 account_id BIGINT NOT NULL,
 profile_id BIGINT NOT NULL,
 model TEXT NOT NULL,
 consented_at TIMESTAMPTZ NOT NULL
);
INSERT INTO chatgpt_plan_task_identity(task_id,run_id,actor_subject,account_id,profile_id,model,consented_at)
SELECT task_id,run_id,actor_subject,account_id,profile_id,model,consented_at
FROM chatgpt_plan_run_authorizations WHERE task_id IS NOT NULL ON CONFLICT DO NOTHING;
DROP TRIGGER IF EXISTS plan_task_identity_no_update ON chatgpt_plan_task_identity;
CREATE TRIGGER plan_task_identity_no_update BEFORE UPDATE ON chatgpt_plan_task_identity
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();

-- This is a partial execution chain, NOT sufficient finding provenance.
-- The responsible runner supplies execution_id; the panel commits this link
-- before asking that runner to start. Original dispatch markers are preserved.
CREATE TABLE IF NOT EXISTS chatgpt_plan_runner_admissions (
 task_id BIGINT NOT NULL,
 intent_id BIGINT NOT NULL,
 execution_id UUID NOT NULL UNIQUE,
 request_digest TEXT NOT NULL CHECK(request_digest ~ '^[0-9a-f]{64}$'),
 run_id UUID NOT NULL,
 actor_subject TEXT NOT NULL,
 account_id BIGINT NOT NULL,
 profile_id BIGINT NOT NULL,
 model TEXT NOT NULL,
 admitted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 PRIMARY KEY(task_id,intent_id),
 FOREIGN KEY(task_id,intent_id) REFERENCES chatgpt_plan_sandbox_dispatches(task_id,intent_id) ON DELETE CASCADE
);
DROP TRIGGER IF EXISTS plan_runner_admission_no_update ON chatgpt_plan_runner_admissions;
CREATE TRIGGER plan_runner_admission_no_update BEFORE UPDATE ON chatgpt_plan_runner_admissions
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();
