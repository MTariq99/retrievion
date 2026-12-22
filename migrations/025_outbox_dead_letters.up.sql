ALTER TABLE outbox_messages
ADD COLUMN status TEXT NOT NULL DEFAULT 'pending'
CHECK (status IN ('pending', 'dead_lettered'));

CREATE INDEX idx_outbox_messages_pending_due
ON outbox_messages (next_attempt_at, created_at)
WHERE status = 'pending';
