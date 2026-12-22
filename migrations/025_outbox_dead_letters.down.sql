DROP INDEX IF EXISTS idx_outbox_messages_pending_due;

ALTER TABLE outbox_messages
DROP COLUMN status;
