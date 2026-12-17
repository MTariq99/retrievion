ALTER TABLE outbox_messages
ADD COLUMN locked_until TIMESTAMPTZ,
ADD COLUMN claim_token UUID;

CREATE INDEX idx_outbox_messages_reclaimable ON outbox_messages (locked_until, next_attempt_at, created_at);