-- The daily limits on live model requests, as one record of the database
-- rather than a setting of each panel process. Panels that share a database
-- can be started with different limits; without a shared record the panel
-- with the highest number decides what the installation may send.
--
-- The ceiling is the lowest limit any panel has declared. A panel started
-- with a lower number lowers it; a panel started with a higher number is
-- bound by the stored one. Only a deliberate raise, recorded in the history,
-- sets it higher.
CREATE TABLE IF NOT EXISTS chatgpt_plan_usage_ceiling (
 id BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),
 account_per_day INT NOT NULL CHECK (account_per_day BETWEEN 1 AND 100000),
 system_per_day INT NOT NULL CHECK (system_per_day BETWEEN 1 AND 100000),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS chatgpt_plan_usage_ceiling_history (
 id BIGSERIAL PRIMARY KEY,
 action TEXT NOT NULL CHECK (action IN ('declared','lowered','raised')),
 account_per_day INT NOT NULL,
 system_per_day INT NOT NULL,
 previous_account_per_day INT,
 previous_system_per_day INT,
 instance UUID NOT NULL,
 recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The ceiling row is not deleted, and it goes up only in a transaction that
-- says so (the deliberate raise sets artex.plan_ceiling_raise for itself).
CREATE OR REPLACE FUNCTION guard_plan_usage_ceiling() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'DELETE' THEN
  RAISE EXCEPTION 'the usage ceiling is not deleted';
 END IF;
 IF (NEW.account_per_day > OLD.account_per_day OR NEW.system_per_day > OLD.system_per_day)
    AND COALESCE(current_setting('artex.plan_ceiling_raise', true), '') <> 'on' THEN
  RAISE EXCEPTION 'the usage ceiling is raised only deliberately';
 END IF;
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plan_usage_ceiling_guard ON chatgpt_plan_usage_ceiling;
CREATE TRIGGER plan_usage_ceiling_guard BEFORE UPDATE OR DELETE ON chatgpt_plan_usage_ceiling
FOR EACH ROW EXECUTE FUNCTION guard_plan_usage_ceiling();

CREATE OR REPLACE FUNCTION reject_plan_usage_ceiling_history_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'the usage ceiling history is append-only';
END;
$$;
DROP TRIGGER IF EXISTS plan_usage_ceiling_history_append_only ON chatgpt_plan_usage_ceiling_history;
CREATE TRIGGER plan_usage_ceiling_history_append_only BEFORE UPDATE OR DELETE ON chatgpt_plan_usage_ceiling_history
FOR EACH ROW EXECUTE FUNCTION reject_plan_usage_ceiling_history_change();
