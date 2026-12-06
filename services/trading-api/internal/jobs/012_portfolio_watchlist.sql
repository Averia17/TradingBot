CREATE TABLE research_portfolio_watchlists (
    account_id uuid PRIMARY KEY,
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    securities jsonb NOT NULL CHECK (jsonb_typeof(securities) = 'array' AND jsonb_array_length(securities) <= 30)
);

CREATE TABLE research_portfolio_watchlist_changes (
    account_id uuid NOT NULL REFERENCES research_portfolio_watchlists(account_id),
    request_id uuid NOT NULL,
    action text NOT NULL CHECK (action IN ('add', 'remove')),
    symbol text NOT NULL,
    security_id text,
    revision bigint NOT NULL CHECK (revision >= 0),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, request_id)
);

ALTER TABLE research_portfolio_refresh
    ADD COLUMN watchlist_revision bigint NOT NULL DEFAULT 0 CHECK (watchlist_revision >= 0);
