CREATE TABLE IF NOT EXISTS notification_telegram_chat_messages (
    destination text NOT NULL,
    message_id bigint NOT NULL CHECK (message_id > 0),
    sent_at timestamptz NOT NULL,
    PRIMARY KEY (destination, message_id)
);

CREATE INDEX IF NOT EXISTS notification_telegram_chat_messages_sent_at
    ON notification_telegram_chat_messages (destination, sent_at);
