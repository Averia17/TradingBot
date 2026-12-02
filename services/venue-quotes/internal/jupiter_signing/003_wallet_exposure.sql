ALTER TABLE jupiter_swap_reservations ADD COLUMN wallet_exposure bytea
    CHECK (wallet_exposure IS NULL OR octet_length(wallet_exposure) > 0);
