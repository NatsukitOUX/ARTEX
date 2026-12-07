-- Local-only model profiles reference a verified OAuth connection. They are
-- deliberately separate from llm_profiles so agents, tasks and failover cannot
-- select them.
CREATE TABLE IF NOT EXISTS chatgpt_plan_model_profiles (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 120),
    credential_type TEXT NOT NULL DEFAULT 'chatgpt_plan_oauth'
        CHECK (credential_type = 'chatgpt_plan_oauth'),
    account_id BIGINT NOT NULL REFERENCES chatgpt_plan_credentials(id) ON DELETE CASCADE,
    model TEXT NOT NULL CHECK (length(model) BETWEEN 1 AND 128),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_chatgpt_plan_model_profiles_account
    ON chatgpt_plan_model_profiles(account_id);
