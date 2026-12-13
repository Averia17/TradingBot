CREATE TABLE IF NOT EXISTS jupiter_research_follow_up_handoffs (
    follow_up_key text PRIMARY KEY,
    job jsonb NOT NULL,
    expires_at timestamptz NOT NULL
);
