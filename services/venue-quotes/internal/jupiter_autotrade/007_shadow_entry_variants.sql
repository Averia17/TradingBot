CREATE TABLE IF NOT EXISTS jupiter_research_shadow_entry_variants (
    owner text NOT NULL,
    slot_utc timestamptz NOT NULL,
    name text NOT NULL,
    due_at timestamptz NOT NULL,
    exit_due_at timestamptz NOT NULL,
    plan jsonb NOT NULL,
    entry_observation jsonb,
    exit_observation jsonb,
    retry_at timestamptz,
    PRIMARY KEY (owner, slot_utc, name),
    FOREIGN KEY (owner, slot_utc) REFERENCES jupiter_research_shadow_windows (owner, slot_utc),
    CHECK (name IN ('delay_5m', 'delay_15m', 'half_size', 'double_size')),
    CHECK (due_at < exit_due_at),
    CHECK (jsonb_typeof(plan) = 'object')
);

CREATE INDEX IF NOT EXISTS jupiter_shadow_entry_variant_entries
    ON jupiter_research_shadow_entry_variants (owner, due_at) WHERE entry_observation IS NULL;

CREATE INDEX IF NOT EXISTS jupiter_shadow_entry_variant_exits
    ON jupiter_research_shadow_entry_variants (owner, exit_due_at)
    WHERE entry_observation IS NOT NULL AND exit_observation IS NULL;
