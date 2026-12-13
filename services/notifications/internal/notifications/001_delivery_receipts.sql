CREATE TABLE IF NOT EXISTS notification_delivery_receipts (
    destination text NOT NULL,
    topic text NOT NULL,
    event_id text NOT NULL,
    payload_sha256 bytea NOT NULL CHECK (octet_length(payload_sha256) = 32),
    attempt text NOT NULL,
    lease_until timestamptz NOT NULL,
    delivered_at timestamptz,
    PRIMARY KEY (destination, topic, event_id)
);

CREATE TABLE IF NOT EXISTS notification_rejected_records (
    destination text NOT NULL,
    topic text NOT NULL,
    kafka_partition integer NOT NULL,
    kafka_offset bigint NOT NULL,
    reason text NOT NULL,
    payload_sha256 bytea NOT NULL CHECK (octet_length(payload_sha256) = 32),
    rejected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (destination, topic, kafka_partition, kafka_offset, payload_sha256)
);
