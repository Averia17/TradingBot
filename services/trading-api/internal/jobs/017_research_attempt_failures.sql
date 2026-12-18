ALTER TABLE research_jobs ADD COLUMN attempt_reporting boolean NOT NULL DEFAULT false;

ALTER TABLE research_jobs DROP CONSTRAINT research_stop_reason_matches_status;
ALTER TABLE research_jobs ADD CONSTRAINT research_stop_reason_matches_status CHECK (
    stop_reason IS NULL
    OR (status = 'failed' AND stop_reason IN ('research_attempts_exhausted', 'research_provider_bad_request'))
    OR (status = 'expired' AND stop_reason = 'research_snapshot_expired')
);

ALTER TABLE research_job_attempts
    ADD COLUMN failure_code text CHECK (failure_code ~ '^[a-z][a-z0-9_]{0,63}$'),
    ADD COLUMN failure_recorded_at timestamptz,
    ADD COLUMN failure_delivered_at timestamptz,
    ADD CHECK ((failure_code IS NULL) = (failure_recorded_at IS NULL)),
    ADD CHECK (failure_delivered_at IS NULL OR failure_recorded_at IS NOT NULL);

CREATE INDEX research_attempt_failures_pending
    ON research_job_attempts (failure_recorded_at, job_id, attempt)
    WHERE failure_recorded_at IS NOT NULL AND failure_delivered_at IS NULL;
