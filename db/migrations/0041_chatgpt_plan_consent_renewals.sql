-- A guarded Plan task's consent lasts one hour and is bound to the login
-- session that gave it. A task held for recovery can outlive both. Its owner
-- may consent again: the authorization row keeps its run id, task, actor,
-- account, profile, model and scope, and only its expiry and login-session
-- version move. A revoked authorization is never renewed. Each renewal is
-- recorded here and the record cannot be changed or removed while the task
-- exists.
CREATE TABLE IF NOT EXISTS chatgpt_plan_consent_renewals (
 id BIGSERIAL PRIMARY KEY,
 task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 run_id UUID NOT NULL,
 actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
 previous_session_version BIGINT NOT NULL,
 session_version BIGINT NOT NULL,
 previous_expires_at TIMESTAMPTZ NOT NULL,
 expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at > renewed_at),
 justification TEXT NOT NULL CHECK (length(btrim(justification)) BETWEEN 1 AND 4096),
 renewed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_consent_renewals_task ON chatgpt_plan_consent_renewals(task_id, id);
DROP TRIGGER IF EXISTS plan_consent_renewal_no_update ON chatgpt_plan_consent_renewals;
CREATE TRIGGER plan_consent_renewal_no_update BEFORE UPDATE ON chatgpt_plan_consent_renewals
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();
CREATE OR REPLACE FUNCTION reject_plan_consent_renewal_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM tasks WHERE id=OLD.task_id) THEN
  RAISE EXCEPTION 'consent renewals are append-only';
 END IF;
 RETURN OLD;
END;
$$;
DROP TRIGGER IF EXISTS plan_consent_renewal_no_delete ON chatgpt_plan_consent_renewals;
CREATE TRIGGER plan_consent_renewal_no_delete BEFORE DELETE ON chatgpt_plan_consent_renewals
FOR EACH ROW EXECUTE FUNCTION reject_plan_consent_renewal_delete();
