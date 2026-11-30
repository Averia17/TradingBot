ALTER TABLE jupiter_execution_attempts
    ADD COLUMN IF NOT EXISTS settlement_expectation jsonb
        CHECK (jsonb_typeof(settlement_expectation) = 'object'),
    ADD COLUMN IF NOT EXISTS settlement jsonb
        CHECK (settlement IS NULL OR (settlement_expectation IS NOT NULL AND jsonb_typeof(settlement) = 'object'));
