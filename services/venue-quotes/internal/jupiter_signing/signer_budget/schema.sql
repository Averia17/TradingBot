CREATE TABLE IF NOT EXISTS jupiter_signer_budget_charges (
    intent_id text PRIMARY KEY,
    reservation_id text NOT NULL UNIQUE,
    policy_sha256 text NOT NULL,
    candidate_sha256 text NOT NULL,
    input_mint text NOT NULL,
    input_amount text NOT NULL,
    fee_lamports text NOT NULL
);

CREATE INDEX IF NOT EXISTS jupiter_signer_budget_policy
    ON jupiter_signer_budget_charges (policy_sha256);
