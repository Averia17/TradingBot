CREATE TABLE IF NOT EXISTS jupiter_research_shadow_checkpoints (
    owner text NOT NULL,
    slot_utc timestamptz NOT NULL,
    due_at timestamptz NOT NULL,
    retry_at timestamptz,
    observation jsonb,
    PRIMARY KEY (owner, slot_utc, due_at),
    FOREIGN KEY (owner, slot_utc) REFERENCES jupiter_research_shadow_windows (owner, slot_utc),
    CHECK (due_at > slot_utc),
    CHECK (observation IS NULL OR jsonb_typeof(observation) = 'object')
);

CREATE INDEX IF NOT EXISTS jupiter_research_shadow_due_checkpoints
    ON jupiter_research_shadow_checkpoints (owner, due_at)
    WHERE observation IS NULL;
