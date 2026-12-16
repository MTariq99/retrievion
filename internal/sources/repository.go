package sources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
)

type (
	ClaimedRun struct{ ID, TenantID, SourceID uuid.UUID }
	RunStats   struct{ Total, New, Updated, Unchanged, Failed int }
)

type Repository struct{ db *sql.DB }

func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

const sourceCols = `id, tenant_id, type, name, config, status, sync_interval_seconds,
	last_synced_at, next_sync_at, created_by, created_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanSource(r rowScanner) (*models.DataSource, error) {
	var s models.DataSource
	var cfg []byte
	var interval sql.NullInt32
	var last, next sql.NullTime
	if err := r.Scan(&s.ID, &s.TenantID, &s.Type, &s.Name, &cfg, &s.Status, &interval,
		&last, &next, &s.CreatedBy, &s.CreatedAt); err != nil {
		return nil, err
	}
	s.Config = json.RawMessage(cfg)
	if interval.Valid {
		v := int(interval.Int32)
		s.SyncIntervalSeconds = &v
	}
	if last.Valid {
		s.LastSyncedAt = &last.Time
	}
	if next.Valid {
		s.NextSyncAt = &next.Time
	}
	return &s, nil
}

func (r *Repository) CreateSource(ctx context.Context, s *models.DataSource) error {
	var next any
	if s.SyncIntervalSeconds != nil {
		next = time.Now().Add(time.Duration(*s.SyncIntervalSeconds) * time.Second)
	}
	insertQuery := `
		INSERT INTO data_sources (
			id,
			tenant_id,
			type,
			name,
			config,
			sync_interval_seconds,
			next_sync_at,
			created_by
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`
	_, err := r.db.ExecContext(ctx, insertQuery,
		s.ID, s.TenantID, s.Type, s.Name, []byte(s.Config),
		s.SyncIntervalSeconds, next, s.CreatedBy)
	if err != nil {
		return errs.RepositoryError(err)
	}
	return nil
}

func (r *Repository) GetSource(ctx context.Context, tenantID, id uuid.UUID) (*models.DataSource, error) {
	if tenantID == uuid.Nil || id == uuid.Nil {
		return nil, errs.ErrMissingRequiredFields
	}
	lookupQuery := `SELECT ` + sourceCols + ` FROM data_sources WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL`
	queryRow := r.db.QueryRowContext(ctx, lookupQuery, id, tenantID)

	s, err := scanSource(queryRow)
	if err != nil {
		return nil, errs.RepositoryError(err)
	}
	return s, nil
}

func (r *Repository) ListSources(ctx context.Context, tenantID uuid.UUID, page, limit int) ([]*models.DataSource, int64, error) {
	offset := (page - 1) * limit

	// Get total number of matching records.
	var total int64

	countQuery := `
        SELECT COUNT(*)
        FROM data_sources
        WHERE tenant_id = $1
          AND deleted_at IS NULL
    `

	err := r.db.QueryRowContext(ctx, countQuery, tenantID).Scan(&total)
	if err != nil {
		return nil, 0, errs.RepositoryError(err)
	}

	// Fetch paginated records.
	listQuery := `
        SELECT ` + sourceCols + `
        FROM data_sources
        WHERE tenant_id = $1
          AND deleted_at IS NULL
        ORDER BY created_at DESC, id DESC
        LIMIT $2 OFFSET $3
    `

	rows, err := r.db.QueryContext(
		ctx,
		listQuery,
		tenantID,
		limit,
		offset,
	)
	if err != nil {
		return nil, 0, errs.RepositoryError(err)
	}
	defer rows.Close()

	out := []*models.DataSource{}

	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, 0, errs.RepositoryError(err)
		}

		out = append(out, s)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, errs.RepositoryError(err)
	}

	return out, total, nil
}

func (r *Repository) DeleteSource(ctx context.Context, tenantID, id uuid.UUID) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return errs.RepositoryError(err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		`UPDATE data_sources SET deleted_at=now(), updated_at=now()
		 WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL`, id, tenantID)
	if err != nil {
		return errs.RepositoryError(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errs.ErrNotFound
	}
	if _, err = tx.ExecContext(ctx,
		`UPDATE documents SET deleted_at=now(), updated_at=now()
		 WHERE tenant_id=$1 AND source_id=$2 AND deleted_at IS NULL`, tenantID, id); err != nil {
		return errs.RepositoryError(err)
	}
	if _, err = tx.ExecContext(ctx,
		`UPDATE sync_runs SET status='failed', error='source deleted', completed_at=now()
		 WHERE source_id=$1 AND status='queued'`, id); err != nil {
		return errs.RepositoryError(err)
	}
	if err := tx.Commit(); err != nil {
		return errs.RepositoryError(err)
	}
	return nil
}

func (r *Repository) EnqueueRun(ctx context.Context, tenantID, sourceID uuid.UUID, requestedBy *uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := r.db.QueryRowContext(ctx, `
		INSERT INTO sync_runs (tenant_id, source_id, requested_by)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
		RETURNING id`, tenantID, sourceID, requestedBy).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, errs.RepositoryError(err)
	}

	// A queued or running run already exists: return it instead of creating another.
	err = r.db.QueryRowContext(ctx, `
		SELECT id FROM sync_runs
		WHERE tenant_id = $1 AND source_id = $2 AND status IN ('queued', 'running')
		LIMIT 1`, tenantID, sourceID).Scan(&id)
	if err != nil {
		return uuid.Nil, errs.RepositoryError(err)
	}
	return id, nil
}

// ClaimRun atomically moves one queued run to running. Safe with several workers.
func (r *Repository) ClaimRun(ctx context.Context) (*ClaimedRun, error) {
	var c ClaimedRun
	err := r.db.QueryRowContext(ctx, `
		UPDATE sync_runs SET status='running', started_at=now(), attempts=attempts+1
		WHERE id = (SELECT id FROM sync_runs WHERE status='queued'
		            ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING id, tenant_id, source_id`).Scan(&c.ID, &c.TenantID, &c.SourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (r *Repository) FinishRun(ctx context.Context, id uuid.UUID, status string, st RunStats, errMsg string) error {
	var e any
	if errMsg != "" {
		e = errMsg
	}
	_, err := r.db.ExecContext(ctx, `
		UPDATE sync_runs SET status=$2, items_total=$3, items_new=$4, items_updated=$5,
		       items_unchanged=$6, items_failed=$7, error=$8, completed_at=now()
		WHERE id=$1`, id, status, st.Total, st.New, st.Updated, st.Unchanged, st.Failed, e)
	return err
}

func (r *Repository) FailStaleRuns(ctx context.Context, olderThan time.Duration) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE sync_runs SET status='failed', error='timed out', completed_at=now()
		WHERE status='running' AND started_at < now() - make_interval(secs => $1)`, olderThan.Seconds())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *Repository) EnqueueDue(ctx context.Context) (int64, error) {
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO sync_runs (id, tenant_id, source_id)
		SELECT gen_random_uuid(), tenant_id, id FROM data_sources
		WHERE deleted_at IS NULL AND status='active' AND next_sync_at IS NOT NULL AND next_sync_at <= now()
		ON CONFLICT DO NOTHING`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *Repository) ListRuns(ctx context.Context, tenantID, sourceID uuid.UUID, page, limit int) ([]*models.SyncRun, int64, error) {
	offset := (page - 1) * limit
	var total int64

	err := r.db.QueryRowContext(ctx, `
        SELECT COUNT(*)
        FROM sync_runs
        WHERE tenant_id = $1
          AND source_id = $2
    `, tenantID, sourceID).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := r.db.QueryContext(ctx, `
        SELECT id, source_id, status, items_total, items_new,
               items_updated, items_unchanged, items_failed,
               error, created_at, started_at, completed_at
        FROM sync_runs
        WHERE tenant_id = $1
          AND source_id = $2
        ORDER BY created_at DESC, id DESC
        LIMIT $3 OFFSET $4
    `, tenantID, sourceID, limit, offset)
	if err != nil {
		return nil, 0, err
	}

	defer rows.Close()

	out := []*models.SyncRun{}

	for rows.Next() {
		var s models.SyncRun
		var e sql.NullString
		var st, co sql.NullTime

		if err := rows.Scan(
			&s.ID,
			&s.SourceID,
			&s.Status,
			&s.ItemsTotal,
			&s.ItemsNew,
			&s.ItemsUpdated,
			&s.ItemsUnchanged,
			&s.ItemsFailed,
			&e,
			&s.CreatedAt,
			&st,
			&co,
		); err != nil {
			return nil, 0, err
		}

		if e.Valid {
			s.Error = &e.String
		}

		if st.Valid {
			s.StartedAt = &st.Time
		}

		if co.Valid {
			s.CompletedAt = &co.Time
		}

		out = append(out, &s)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return out, total, nil
}

func (r *Repository) MarkSynced(ctx context.Context, sourceID uuid.UUID, success bool) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE data_sources SET
		       last_synced_at = CASE WHEN $2::boolean THEN now() ELSE last_synced_at END,
		       updated_at = now(),
		       next_sync_at = CASE WHEN sync_interval_seconds IS NULL THEN NULL
		                           ELSE now() + make_interval(secs => sync_interval_seconds) END
		WHERE id = $1`, sourceID, success)
	return errs.RepositoryError(err)
}

// -----------------------------------------------------------------------------
// Document snapshot ingestion
// -----------------------------------------------------------------------------

func (r *Repository) getLatestVersion(ctx context.Context, tx *sql.Tx, docID uuid.UUID) (*models.LatestDocumentVersion, error) {
	var latest models.LatestDocumentVersion
	docVersionLookup := `
		SELECT
			v.version,
			v.content_hash,
			v.status,
			COALESCE(j.status, '')
		FROM document_versions v
		LEFT JOIN ingestion_jobs j
			ON j.document_version_id = v.id
		WHERE v.document_id = $1
		ORDER BY v.version DESC
		LIMIT 1
	`
	err := tx.QueryRowContext(ctx, docVersionLookup, docID).Scan(
		&latest.Version,
		&latest.ContentHash,
		&latest.Status,
		&latest.JobStatus,
	)

	if errors.Is(err, sql.ErrNoRows) {
		return &latest, nil
	}

	if err != nil {
		return nil, errs.RepositoryError(err)
	}

	return &latest, nil
}

func (r *Repository) createDocumentVersion(ctx context.Context, tx *sql.Tx, docID uuid.UUID, versionID uuid.UUID, version int, contentHash string, storageKey string) error {
	insertDocumentVer := `INSERT INTO document_versions (
			id,
			document_id,
			version,
			content_hash,
			storage_key,
			status,
			created_at,
			updated_at
		)
		VALUES ($1, $2, $3, $4, $5, 'pending', now(), now())
	`
	_, err := tx.ExecContext(ctx, insertDocumentVer, versionID, docID, version, contentHash, storageKey)

	return errs.RepositoryError(err)
}

func (r *Repository) createIngestionJob(ctx context.Context, tx *sql.Tx, jobID uuid.UUID, tenantID uuid.UUID, docID uuid.UUID, versionID uuid.UUID) error {
	insertIngestionJob := `
		INSERT INTO ingestion_jobs (
			id,
			tenant_id,
			document_id,
			document_version_id
		)
		VALUES ($1, $2, $3, $4)
	`
	_, err := tx.ExecContext(ctx, insertIngestionJob, jobID, tenantID, docID, versionID)

	return errs.RepositoryError(err)
}

func (r *Repository) createOutboxEvent(ctx context.Context, tx *sql.Tx, jobID uuid.UUID, payload string) error {
	insertOutBoxEvent := `
		INSERT INTO ingestion_outbox (
			id,
			event_type,
			aggregate_id,
			payload,
			attempts,
			next_attempt_at,
			created_at
		)
		VALUES (
			$1,
			'ingestion.job.created',
			$2,
			$3::jsonb,
			0,
			now(),
			now()
		)
	`
	_, err := tx.ExecContext(ctx, insertOutBoxEvent, uuid.New(), jobID, payload)

	return errs.RepositoryError(err)
}

func (r *Repository) upsertDocument(ctx context.Context, tx *sql.Tx, newID uuid.UUID, in SnapshotInput, name string) (uuid.UUID, error) {
	upsertDocument := `
		INSERT INTO documents (
			id, tenant_id, name, mime_type, status,
			source_id, source_uri, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, 'pending', $5, $6, now(), now())
		ON CONFLICT (tenant_id, source_id, source_uri) WHERE deleted_at IS NULL
		DO UPDATE SET name = EXCLUDED.name, updated_at = now()
		RETURNING id`
	var docID uuid.UUID
	err := tx.QueryRowContext(ctx, upsertDocument, newID, in.TenantID, name, in.MIME, in.SourceID, in.URI).Scan(&docID)
	if err != nil {
		return uuid.Nil, errs.RepositoryError(err)
	}
	return docID, nil
}

// peekLatestVersion returns (nil, nil) when the document or its versions don't exist yet.
func (r *Repository) peekLatestVersion(ctx context.Context, tenantID, sourceID uuid.UUID, uri string) (*models.LatestDocumentVersion, error) {
	var latest models.LatestDocumentVersion
	err := r.db.QueryRowContext(
		ctx, `
		SELECT v.version, v.content_hash, v.status, COALESCE(j.status, '')
		FROM documents d
		JOIN document_versions v ON v.document_id = d.id
		LEFT JOIN ingestion_jobs j ON j.document_version_id = v.id
		WHERE d.tenant_id = $1
		  AND d.source_id = $2
		  AND d.source_uri = $3
		  AND d.deleted_at IS NULL
		ORDER BY v.version DESC
		LIMIT 1`,
		tenantID, sourceID, uri,
	).Scan(&latest.Version, &latest.ContentHash, &latest.Status, &latest.JobStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errs.RepositoryError(err)
	}
	return &latest, nil
}

func (r *Repository) SaveCredentials(ctx context.Context, tenantId, sourceId uuid.UUID, cipherText []byte, keyVersion string) error {
	if tenantId == uuid.Nil || sourceId == uuid.Nil || len(cipherText) == 0 || keyVersion == "" {
		return errs.ErrMissingRequiredFields
	}
	updateDataSource := `
		UPDATE data_sources
		SET credentials_encrypted = $1,
		    credentials_key_version = $2,
		    updated_at = now()
		WHERE id = $3
		  AND tenant_id = $4
		  AND type = 'database'
		  AND deleted_at IS NULL
	`
	result, err := r.db.ExecContext(ctx, updateDataSource, cipherText, keyVersion, sourceId, tenantId)
	if err != nil {
		return errs.RepositoryError(err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return errs.RepositoryError(err)
	}
	if rowsAffected == 0 {
		return errs.ErrNotFound
	}
	return nil
}

func (r *Repository) GetCredentials(ctx context.Context, tenantID, sourceID uuid.UUID) ([]byte, string, error) {
	if tenantID == uuid.Nil || sourceID == uuid.Nil {
		return nil, "", errs.ErrMissingRequiredFields
	}

	var ciphertext []byte
	var keyVersion string

	credentialsLookup := `
		SELECT credentials_encrypted, credentials_key_version
		FROM data_sources
		WHERE id = $1
		  AND tenant_id = $2
		  AND type = 'database'
		  AND deleted_at IS NULL
	`
	err := r.db.QueryRowContext(
		ctx, credentialsLookup,
		sourceID,
		tenantID,
	).Scan(&ciphertext, &keyVersion)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", errs.ErrNotFound
	}

	if err != nil {
		return nil, "", errs.RepositoryError(err)
	}

	if len(ciphertext) == 0 || keyVersion == "" {
		return nil, "", fmt.Errorf("database source %s has no stored credentials", sourceID)
	}

	return ciphertext, keyVersion, nil
}

func (r *Repository) CreateDatabaseSourceWithCredentials(ctx context.Context, s *models.DataSource, ciphertext []byte, keyVersion string) (uuid.UUID, error) {
	if s == nil || s.ID == uuid.Nil || s.TenantID == uuid.Nil || s.CreatedBy == uuid.Nil || s.Type != consts.SourceTypeDatabase || len(ciphertext) == 0 || keyVersion == "" {
		return uuid.Nil, errs.ErrMissingRequiredFields
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, errs.RepositoryError(err)
	}
	defer tx.Rollback()

	var interval any
	if s.SyncIntervalSeconds != nil {
		interval = *s.SyncIntervalSeconds
	}

	_, err = tx.ExecContext(
		ctx, `
		INSERT INTO data_sources (
			id,
			tenant_id,
			type,
			name,
			config,
			credentials_encrypted,
			credentials_key_version,
			sync_interval_seconds,
			next_sync_at,
			created_by
		)
		VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			CASE
				WHEN $8::int IS NULL THEN NULL
				ELSE now() + make_interval(secs => $8)
			END,
			$9
		)
	`,
		s.ID,
		s.TenantID,
		s.Type,
		s.Name,
		[]byte(s.Config),
		ciphertext,
		keyVersion,
		interval,
		s.CreatedBy,
	)
	if err != nil {
		return uuid.Nil, errs.RepositoryError(err)
	}

	var runID uuid.UUID
	err = tx.QueryRowContext(ctx, `
		INSERT INTO sync_runs (
			tenant_id,
			source_id,
			requested_by
		)
		VALUES ($1, $2, $3)
		RETURNING id
	`, s.TenantID, s.ID, s.CreatedBy).Scan(&runID)
	if err != nil {
		return uuid.Nil, errs.RepositoryError(err)
	}

	if err := tx.Commit(); err != nil {
		return uuid.Nil, errs.RepositoryError(err)
	}

	return runID, nil
}
