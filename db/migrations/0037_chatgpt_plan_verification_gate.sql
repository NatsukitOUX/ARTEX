-- A runner receipt plus task-owned traffic is not an execution lineage.
-- Until an execution-exclusive capture chain and verifier exist, no guarded
-- Plan finding may be promoted to verified, including by retest/import paths.
-- Keep observations and bindings available for investigation.
CREATE OR REPLACE FUNCTION chatgpt_plan_task_is_guarded(tid BIGINT)
RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM chatgpt_plan_task_identity WHERE task_id=tid)
 OR EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations WHERE task_id=tid)
 OR EXISTS(SELECT 1 FROM chatgpt_plan_sandbox_dispatches WHERE task_id=tid)
$$;

-- Findings can outlive deleted tasks. Retain the closed gate independently of
-- task/account deletion; this is a classification hold, not execution proof.
CREATE TABLE IF NOT EXISTS chatgpt_plan_finding_holds (
 finding_id BIGINT PRIMARY KEY REFERENCES findings(id) ON DELETE CASCADE,
 original_task_id BIGINT NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
SELECT id,task_id FROM findings WHERE chatgpt_plan_task_is_guarded(task_id)
ON CONFLICT DO NOTHING;
DROP TRIGGER IF EXISTS plan_finding_hold_no_update ON chatgpt_plan_finding_holds;
CREATE TRIGGER plan_finding_hold_no_update BEFORE UPDATE ON chatgpt_plan_finding_holds
FOR EACH ROW EXECUTE FUNCTION reject_plan_assessment_update();

-- A hold may disappear only together with its finding. The cascade from
-- findings runs after the parent row is gone, so it passes this check.
CREATE OR REPLACE FUNCTION reject_plan_finding_hold_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT 1 FROM findings WHERE id=OLD.finding_id) THEN
  RAISE EXCEPTION 'guarded Plan finding holds are immutable';
 END IF;
 RETURN OLD;
END
$$;
DROP TRIGGER IF EXISTS plan_finding_hold_no_delete ON chatgpt_plan_finding_holds;
CREATE TRIGGER plan_finding_hold_no_delete BEFORE DELETE ON chatgpt_plan_finding_holds
FOR EACH ROW EXECUTE FUNCTION reject_plan_finding_hold_delete();

-- Task deletion cascades away every row that classifies the task as guarded
-- and detaches its findings (task_id SET NULL). Record any hold that was not
-- yet written (finding stored before the task became guarded through a path
-- without its own trigger, or concurrently with the identity row) while the
-- classification is still readable.
CREATE OR REPLACE FUNCTION hold_plan_findings_before_task_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF chatgpt_plan_task_is_guarded(OLD.id) THEN
  INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
  SELECT id,task_id FROM findings WHERE task_id=OLD.id
  ON CONFLICT DO NOTHING;
 END IF;
 RETURN OLD;
END
$$;
DROP TRIGGER IF EXISTS plan_task_delete_hold_findings ON tasks;
CREATE TRIGGER plan_task_delete_hold_findings BEFORE DELETE ON tasks
FOR EACH ROW EXECUTE FUNCTION hold_plan_findings_before_task_delete();

CREATE OR REPLACE FUNCTION hold_existing_plan_findings()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
 SELECT id,task_id FROM findings WHERE task_id=NEW.task_id
 ON CONFLICT DO NOTHING;
 RETURN NEW;
END
$$;
DROP TRIGGER IF EXISTS plan_identity_hold_findings ON chatgpt_plan_task_identity;
CREATE TRIGGER plan_identity_hold_findings AFTER INSERT ON chatgpt_plan_task_identity
FOR EACH ROW EXECUTE FUNCTION hold_existing_plan_findings();

CREATE OR REPLACE FUNCTION reject_incomplete_plan_verification()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE guarded BOOLEAN;
BEGIN
 guarded := chatgpt_plan_task_is_guarded(NEW.task_id);
 IF guarded THEN
  INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
  VALUES(NEW.id,NEW.task_id) ON CONFLICT DO NOTHING;
 ELSIF TG_OP='UPDATE' AND OLD.task_id IS DISTINCT FROM NEW.task_id
  AND chatgpt_plan_task_is_guarded(OLD.task_id) THEN
  -- Reassigning a finding away from a guarded task does not launder it.
  INSERT INTO chatgpt_plan_finding_holds(finding_id,original_task_id)
  VALUES(NEW.id,OLD.task_id) ON CONFLICT DO NOTHING;
 END IF;
 IF NEW.verification_status='verified' AND (
  guarded OR EXISTS(SELECT 1 FROM chatgpt_plan_finding_holds WHERE finding_id=NEW.id)
 ) THEN
  RAISE EXCEPTION 'guarded Plan execution provenance is incomplete; verification blocked';
 END IF;
 RETURN NEW;
END
$$;
DROP TRIGGER IF EXISTS plan_finding_verification_gate ON findings;
CREATE TRIGGER plan_finding_verification_gate AFTER INSERT OR UPDATE ON findings
FOR EACH ROW EXECUTE FUNCTION reject_incomplete_plan_verification();
