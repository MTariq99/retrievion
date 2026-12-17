DROP INDEX IF EXISTS idx_outbox_messages_reclaimable;

ALTER TABLE outbox_messages
DROP COLUMN IF EXISTS claim_token,
DROP COLUMN IF EXISTS locked_until;