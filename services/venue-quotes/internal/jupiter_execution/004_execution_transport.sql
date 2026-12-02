ALTER TABLE jupiter_execution_attempts
    ADD COLUMN execution_transport text NOT NULL DEFAULT '',
    ALTER COLUMN provider_request_id DROP NOT NULL,
    ADD CONSTRAINT jupiter_execution_transport_identity CHECK (
        (execution_transport = '' AND provider_request_id IS NOT NULL AND provider_request_id <> '')
        OR (execution_transport = 'solana_rpc' AND provider_request_id IS NULL)
    );
