CREATE UNIQUE INDEX documents_source_uri_uniq ON documents (tenant_id, source_id, source_uri)
WHERE
    deleted_at IS NULL;

ALTER TABLE document_versions
ADD CONSTRAINT document_versions_doc_ver_uniq UNIQUE (document_id, version);