CREATE TABLE IF NOT EXISTS jupiter_autotrade_attempts (
    owner text NOT NULL,
    slot_utc timestamptz NOT NULL CHECK (slot_utc = date_trunc('minute', slot_utc, 'UTC')),
    decision_id text NOT NULL CHECK (decision_id ~ '^[A-Za-z0-9._:-]{1,128}$'),
    intent_id uuid NOT NULL,
    reservation_id uuid NOT NULL,
    side text NOT NULL CHECK (side IN ('BUY', 'SELL')),
    raw_amount text NOT NULL CHECK (raw_amount ~ '^[1-9][0-9]{0,19}$'),
    wallet_sha256 text NOT NULL CHECK (wallet_sha256 ~ '^[a-f0-9]{64}$'),
    max_execution_cost_bps smallint NOT NULL CHECK (max_execution_cost_bps BETWEEN 0 AND 1000),
    expires_at timestamptz NOT NULL CHECK (expires_at > slot_utc),
    claimed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    signature text UNIQUE CHECK (signature ~ '^[1-9A-HJ-NP-Za-km-z]{64,88}$'),
    outcome text CHECK (outcome IN ('settled', 'failed', 'cancelled')),
    finished_at timestamptz,
    PRIMARY KEY (owner, slot_utc),
    UNIQUE (owner, decision_id),
    UNIQUE (intent_id),
    UNIQUE (reservation_id),
    CHECK (intent_id <> reservation_id),
    CHECK ((outcome IS NULL) = (finished_at IS NULL)),
    CHECK (outcome IS NULL OR (signature IS NULL) = (outcome = 'cancelled'))
);

CREATE UNIQUE INDEX IF NOT EXISTS jupiter_autotrade_one_active_per_owner
    ON jupiter_autotrade_attempts (owner) WHERE outcome IS NULL;
