CREATE TABLE research_portfolio_dispatch (
    job_id uuid PRIMARY KEY REFERENCES research_jobs(id),
    account_id uuid NOT NULL,
    request_id uuid NOT NULL,
    received_at timestamptz,
    FOREIGN KEY (account_id, request_id) REFERENCES research_portfolio_refresh(account_id, request_id)
);
