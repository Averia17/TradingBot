CREATE TABLE research_portfolio_notifications (
    event_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job_id uuid NOT NULL REFERENCES research_jobs(id),
    account_id uuid NOT NULL,
    status text NOT NULL CHECK (status IN ('leased', 'completed', 'failed', 'expired')),
    delivered_at timestamptz,
    UNIQUE (job_id, status)
);

CREATE INDEX research_portfolio_refresh_job_id ON research_portfolio_refresh (job_id);
CREATE INDEX research_portfolio_notifications_pending
    ON research_portfolio_notifications (account_id, event_id) WHERE delivered_at IS NULL;

CREATE FUNCTION record_portfolio_research_notification() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO research_portfolio_notifications (job_id, account_id, status)
    SELECT NEW.id, account_id, NEW.status
    FROM research_portfolio_refresh
    WHERE job_id = NEW.id
    LIMIT 1
    ON CONFLICT (job_id, status) DO NOTHING;
    RETURN NEW;
END;
$$;

CREATE TRIGGER portfolio_research_notification
    AFTER UPDATE OF status ON research_jobs FOR EACH ROW
    WHEN (OLD.status IS DISTINCT FROM NEW.status
        AND NEW.analysis_mode = 'prepared_provider'
        AND NEW.status IN ('leased', 'completed', 'failed', 'expired'))
    EXECUTE FUNCTION record_portfolio_research_notification();
