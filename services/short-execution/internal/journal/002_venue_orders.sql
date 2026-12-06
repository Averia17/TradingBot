ALTER TABLE short_execution_attempts
    ADD COLUMN venue_order_id text CHECK (venue_order_id ~ '^[1-9][0-9]{0,19}$'),
    DROP CONSTRAINT short_execution_attempts_signature_check,
    ADD CONSTRAINT short_execution_attempts_signature_check
        CHECK (signature ~ '^([1-9A-HJ-NP-Za-km-z]{64,88}|[0-9a-f]{64})$');
