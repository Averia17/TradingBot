ALTER TABLE jupiter_swap_reservations
    ADD COLUMN failed_proof bytea,
    ADD CONSTRAINT jupiter_reservation_one_settlement
        CHECK (failed_proof IS NULL OR (settled_proof IS NULL AND signed_binding IS NOT NULL));
