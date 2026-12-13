ALTER TABLE jupiter_research_shadow_windows
    ADD COLUMN IF NOT EXISTS exit_due_at timestamptz,
    ADD COLUMN IF NOT EXISTS exit_retry_at timestamptz,
    ADD COLUMN IF NOT EXISTS exit_observation jsonb CHECK (jsonb_typeof(exit_observation) = 'object');

CREATE INDEX IF NOT EXISTS jupiter_research_shadow_due_exits
    ON jupiter_research_shadow_windows (owner, exit_due_at)
    WHERE exit_due_at IS NOT NULL AND exit_observation IS NULL;
