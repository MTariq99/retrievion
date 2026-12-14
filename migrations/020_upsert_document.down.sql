ALTER TABLE document_versions
DROP CONSTRAINT IF EXISTS document_versions_doc_ver_uniq;

DROP INDEX IF EXISTS documents_source_uri_uniq;