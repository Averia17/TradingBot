CREATE TABLE IF NOT EXISTS jupiter_research_follow_up_outcomes (
    job_id uuid PRIMARY KEY,
    owner text NOT NULL,
    due_at timestamptz NOT NULL,
    measurement jsonb NOT NULL,
    measured_at timestamptz
);
