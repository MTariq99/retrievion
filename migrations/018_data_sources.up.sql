CREATE TABLE data_sources (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    type TEXT NOT NULL CHECK (type IN ('web', 'database')),
    name TEXT NOT NULL,
    config JSONB NOT NULL DEFAULT '{}'::jsonb,
    credentials_encrypted BYTEA, -- used by the database connector later
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused', 'error')),
    sync_interval_seconds INT CHECK (
        sync_interval_seconds IS NULL
        OR sync_interval_seconds >= 300
    ),
    last_synced_at TIMESTAMPTZ,
    next_sync_at TIMESTAMPTZ,
    created_by UUID NOT NULL REFERENCES users (id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX data_sources_tenant_name_idx ON data_sources (tenant_id, lower(name))
WHERE
    deleted_at IS NULL;

CREATE INDEX data_sources_due_idx ON data_sources (next_sync_at)
WHERE
    deleted_at IS NULL
    AND status = 'active'
    AND next_sync_at IS NOT NULL;

CREATE TABLE sync_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id UUID NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    source_id UUID NOT NULL REFERENCES data_sources (id) ON DELETE CASCADE,
    status TEXT NOT NULL DEFAULT 'queued' CHECK (
        status IN ('queued', 'running', 'completed', 'failed')
    ),
    attempts INT NOT NULL DEFAULT 0,
    items_total INT NOT NULL DEFAULT 0,
    items_new INT NOT NULL DEFAULT 0,
    items_updated INT NOT NULL DEFAULT 0,
    items_unchanged INT NOT NULL DEFAULT 0,
    items_failed INT NOT NULL DEFAULT 0,
    error TEXT,
    requested_by UUID REFERENCES users (id), -- NULL = scheduled
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ
);

-- sync_runs doubles as the work queue; the worker claims 'queued' rows.
CREATE INDEX sync_runs_queue_idx ON sync_runs (created_at)
WHERE
    status = 'queued';

CREATE INDEX sync_runs_source_idx ON sync_runs (source_id, created_at DESC);

-- At most one queued/running run per source, so repeated "sync now" clicks do not pile up.
CREATE UNIQUE INDEX sync_runs_one_active_idx ON sync_runs (source_id)
WHERE
    status IN ('queued', 'running');

ALTER TABLE documents
ADD COLUMN source_id UUID REFERENCES data_sources (id) ON DELETE SET NULL,
ADD COLUMN source_uri TEXT;

-- One live document per (tenant, source, url). Re-syncs add versions to it.
CREATE UNIQUE INDEX documents_source_uri_idx ON documents (tenant_id, source_id, source_uri)
WHERE
    source_id IS NOT NULL
    AND deleted_at IS NULL;
