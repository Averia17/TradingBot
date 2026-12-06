CREATE TABLE IF NOT EXISTS jupiter_trade_modes (
    owner text PRIMARY KEY,
    manual boolean NOT NULL,
    live boolean NOT NULL,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS jupiter_trade_reviews (
    id uuid PRIMARY KEY,
    owner text NOT NULL REFERENCES jupiter_trade_modes (owner),
    revision bigint NOT NULL,
    trade jsonb NOT NULL,
    prepared jsonb NOT NULL,
    expires_at timestamptz NOT NULL,
    status text NOT NULL DEFAULT 'waiting' CHECK (status IN ('waiting', 'approved', 'declined', 'consumed', 'expired')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE UNIQUE INDEX IF NOT EXISTS jupiter_trade_one_open_review
    ON jupiter_trade_reviews (owner) WHERE status IN ('waiting', 'approved');
