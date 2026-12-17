ALTER TABLE llm_runs
DROP CONSTRAINT IF EXISTS llm_runs_conversation_id_fkey;

ALTER TABLE llm_runs
ADD CONSTRAINT llm_runs_conversation_id_fkey FOREIGN KEY (conversation_id) REFERENCES conversations (id) ON DELETE SET NULL;