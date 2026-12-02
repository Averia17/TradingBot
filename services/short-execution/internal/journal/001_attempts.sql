CREATE TABLE short_execution_attempts (
    id text PRIMARY KEY CHECK (id ~ '^[A-Za-z0-9._:-]{1,128}$'),
    scope text NOT NULL CHECK (scope ~ '^[A-Za-z0-9._:-]{1,192}$'),
    intent_hash text NOT NULL CHECK (intent_hash ~ '^[0-9a-f]{64}$'),
    prepared bytea NOT NULL CHECK (octet_length(prepared) BETWEEN 2 AND 1048576),
    expires_at timestamptz NOT NULL,
    status text NOT NULL CHECK (status IN ('prepared', 'expired', 'submitting', 'submitted', 'unknown', 'finalized', 'failed')),
    signed_hash text CHECK (signed_hash ~ '^[0-9a-f]{64}$'),
    signature text UNIQUE CHECK (signature ~ '^[1-9A-HJ-NP-Za-km-z]{64,88}$'),
    evidence bytea CHECK (octet_length(evidence) BETWEEN 2 AND 1048576),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (scope, intent_hash),
    CHECK ((status IN ('prepared', 'expired') AND signed_hash IS NULL AND signature IS NULL)
        OR (status IN ('submitting', 'submitted', 'unknown', 'finalized', 'failed') AND signed_hash IS NOT NULL AND signature IS NOT NULL)),
    CHECK ((status IN ('finalized', 'failed')) = (evidence IS NOT NULL))
);

CREATE UNIQUE INDEX short_execution_single_active_attempt ON short_execution_attempts (scope)
    WHERE status IN ('prepared', 'submitting', 'submitted', 'unknown');
