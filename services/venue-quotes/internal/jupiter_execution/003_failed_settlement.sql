ALTER TABLE jupiter_execution_attempts
    ADD COLUMN failed_settlement jsonb,
    ADD CONSTRAINT jupiter_execution_one_settlement
        CHECK (failed_settlement IS NULL OR
            (settlement IS NULL AND settlement_expectation IS NOT NULL AND jsonb_typeof(failed_settlement) = 'object'));
