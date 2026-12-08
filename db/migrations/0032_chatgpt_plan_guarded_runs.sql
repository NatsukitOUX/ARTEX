-- Guarded local runs are separate from task/provider routing. Existing OAuth
-- records remain unowned until their owner reconnects through OAuth.
ALTER TABLE chatgpt_plan_credentials ADD COLUMN IF NOT EXISTS owner_subject TEXT;

CREATE TABLE IF NOT EXISTS chatgpt_plan_run_authorizations (
    run_id UUID PRIMARY KEY,
    actor_subject TEXT NOT NULL CHECK (actor_subject <> ''),
    session_version BIGINT NOT NULL,
    account_id BIGINT NOT NULL REFERENCES chatgpt_plan_credentials(id) ON DELETE CASCADE,
    profile_id BIGINT NOT NULL REFERENCES chatgpt_plan_model_profiles(id) ON DELETE CASCADE,
    model TEXT NOT NULL,
    authorization_scope TEXT NOT NULL CHECK (authorization_scope = 'synthetic_local_fixture'),
    consented_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_run_authorizations_account
    ON chatgpt_plan_run_authorizations(account_id);
