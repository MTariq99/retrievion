DROP INDEX IF EXISTS documents_source_uri_idx;
ALTER TABLE documents DROP COLUMN IF EXISTS source_uri, DROP COLUMN IF EXISTS source_id;
DROP TABLE IF EXISTS sync_runs;
DROP TABLE IF EXISTS data_sources;
