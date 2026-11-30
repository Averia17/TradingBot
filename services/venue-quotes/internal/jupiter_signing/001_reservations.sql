CREATE TABLE jupiter_reservation_wallet (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    owner text NOT NULL UNIQUE,
    snapshot bytea NOT NULL
);

CREATE TABLE jupiter_swap_reservations (
    intent_id uuid PRIMARY KEY,
    reservation_id uuid NOT NULL UNIQUE,
    owner text NOT NULL REFERENCES jupiter_reservation_wallet(owner),
    terms bytea NOT NULL,
    input_account text NOT NULL,
    input_amount numeric(20,0) NOT NULL CHECK (input_amount BETWEEN 1 AND 18446744073709551615),
    maximum_fee_lamports numeric(20,0) NOT NULL CHECK (maximum_fee_lamports BETWEEN 1 AND 18446744073709551615),
    minimum_slot numeric(20,0) NOT NULL CHECK (minimum_slot BETWEEN 1 AND 18446744073709551615),
    expires_at timestamptz NOT NULL,
    signed_hash text UNIQUE CHECK (signed_hash ~ '^[0-9a-f]{64}$'),
    signature text UNIQUE,
    signed_binding bytea,
    settled_proof bytea,
    CHECK ((signed_binding IS NULL) = (signed_hash IS NULL)),
    CHECK ((signed_binding IS NULL) = (signature IS NULL)),
    CHECK (settled_proof IS NULL OR signed_binding IS NOT NULL)
);
