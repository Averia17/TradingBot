ALTER TABLE research_jobs ADD COLUMN stop_reason text;
ALTER TABLE research_jobs ADD CONSTRAINT research_stop_reason_matches_status CHECK (
    stop_reason IS NULL
    OR (status = 'failed' AND stop_reason = 'research_attempts_exhausted')
    OR (status = 'expired' AND stop_reason = 'research_snapshot_expired')
);
