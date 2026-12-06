ALTER TABLE jupiter_trade_reviews
    ADD COLUMN IF NOT EXISTS price_limit jsonb,
    ADD COLUMN IF NOT EXISTS approved_until timestamptz,
    ADD COLUMN IF NOT EXISTS result text,
    ALTER COLUMN prepared DROP NOT NULL,
    ALTER COLUMN expires_at DROP NOT NULL;

UPDATE jupiter_trade_reviews SET status='expired', updated_at=clock_timestamp()
WHERE price_limit IS NULL AND status IN ('waiting','approved');
