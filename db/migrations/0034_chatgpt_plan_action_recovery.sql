-- A sandbox dispatch may have reached its target even when the panel died
-- before receiving the runner response. Keep an irreversible-in-software
-- marker until an operator reconciles the action; transcript replay is not
-- proof that the external side effect did not happen.
CREATE TABLE IF NOT EXISTS chatgpt_plan_sandbox_dispatches (
    task_id BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    intent_id BIGINT NOT NULL REFERENCES exploration_nodes(id) ON DELETE CASCADE,
    first_dispatched_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, intent_id)
);
