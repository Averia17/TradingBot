CREATE TABLE research_portfolio_refresh (
    account_id uuid NOT NULL,
    request_id uuid NOT NULL,
    job_id uuid NOT NULL REFERENCES research_jobs(id),
    snapshot_at timestamptz NOT NULL,
    market_as_of timestamptz NOT NULL CHECK (market_as_of <= snapshot_at),
    PRIMARY KEY (account_id, request_id)
);

CREATE INDEX research_portfolio_refresh_job ON research_portfolio_refresh (account_id, job_id);
CREATE INDEX research_portfolio_refresh_active ON research_portfolio_refresh (account_id, snapshot_at DESC);
