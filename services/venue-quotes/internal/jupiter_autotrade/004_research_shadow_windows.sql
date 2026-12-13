CREATE TABLE IF NOT EXISTS jupiter_research_shadow_windows (
    owner text NOT NULL,
    slot_utc timestamptz NOT NULL,
    job_id uuid NOT NULL,
    before_observation jsonb NOT NULL,
    after_observation jsonb,
    PRIMARY KEY (owner, slot_utc),
    CHECK (jsonb_typeof(before_observation) = 'object'),
    CHECK (after_observation IS NULL OR jsonb_typeof(after_observation) = 'object')
);
