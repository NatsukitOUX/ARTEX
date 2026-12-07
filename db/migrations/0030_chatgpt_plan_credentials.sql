-- OAuth credentials are separate from API-key LLM profiles. No agent or
-- failover query reads this table. Token columns are sealed by db/secrets.go.
CREATE TABLE IF NOT EXISTS chatgpt_plan_host (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    host_id TEXT NOT NULL CHECK (host_id LIKE 'urn:uuid:%')
);

CREATE TABLE IF NOT EXISTS chatgpt_plan_credentials (
    id BIGSERIAL PRIMARY KEY,
    client_id TEXT NOT NULL UNIQUE CHECK (client_id <> '' AND client_id <> 'dynamic_agent_client'),
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL CHECK (subject <> ''),
    email TEXT NOT NULL DEFAULT '',
    scopes TEXT NOT NULL DEFAULT '',
    access_token TEXT NOT NULL,
    refresh_token TEXT NOT NULL,
    id_token TEXT NOT NULL,
    token_type TEXT NOT NULL CHECK (token_type = 'Bearer'),
    expires_at TIMESTAMPTZ NOT NULL,
    revision BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
