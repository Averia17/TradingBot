ALTER TABLE jupiter_autotrade_attempts
    ADD COLUMN IF NOT EXISTS review_after_hours integer NOT NULL DEFAULT 0 CHECK (review_after_hours BETWEEN 0 AND 8760),
    ADD COLUMN IF NOT EXISTS position_before_raw text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS jupiter_position_review_deferrals (
    owner text PRIMARY KEY,
    wallet_sha256 text NOT NULL CHECK (wallet_sha256 ~ '^[a-f0-9]{64}$'),
    slot_utc timestamptz NOT NULL,
    decision_id text NOT NULL,
    review_at timestamptz NOT NULL CHECK (review_at > slot_utc)
);
