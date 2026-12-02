CREATE TABLE jupiter_phantom_canary_runs (
    run_id uuid PRIMARY KEY,
    owner text NOT NULL,
    stage text NOT NULL DEFAULT 'started' CHECK (stage IN (
        'started', 'buy_prepared', 'buy_signed', 'buy_submitting', 'buy_settled',
        'sell_prepared', 'sell_signed', 'sell_submitting', 'complete', 'failed'
    )),
    payload jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(payload) = 'object')
);

CREATE UNIQUE INDEX jupiter_phantom_canary_one_active_per_owner
    ON jupiter_phantom_canary_runs (owner) WHERE stage <> 'complete';

CREATE TABLE jupiter_phantom_canary_legs (
    run_id uuid NOT NULL REFERENCES jupiter_phantom_canary_runs (run_id),
    side text NOT NULL CHECK (side IN ('buy', 'sell')),
    intent_id uuid NOT NULL UNIQUE,
    reservation_id uuid NOT NULL UNIQUE,
    PRIMARY KEY (run_id, side)
);
