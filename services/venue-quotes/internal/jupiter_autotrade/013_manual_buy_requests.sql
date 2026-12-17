CREATE TABLE IF NOT EXISTS jupiter_manual_buy_requests (
    id uuid PRIMARY KEY,
    owner text NOT NULL REFERENCES jupiter_trade_modes (owner),
    revision bigint NOT NULL,
    symbol text NOT NULL,
    raw_amount text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL DEFAULT (clock_timestamp() + interval '2 minutes'),
    lease_until timestamptz,
    result text,
    finished_at timestamptz
);

CREATE UNIQUE INDEX IF NOT EXISTS jupiter_one_pending_manual_buy
    ON jupiter_manual_buy_requests (owner) WHERE result IS NULL;
