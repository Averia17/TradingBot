ALTER TABLE jupiter_autotrade_attempts
    ADD COLUMN IF NOT EXISTS asset_mint text NOT NULL DEFAULT '';
