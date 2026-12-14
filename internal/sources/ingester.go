// package sources

// import (
// 	"bytes"
// 	"context"
// 	"database/sql"
// 	"encoding/json"
// 	"errors"
// 	"fmt"
// 	"io"
// 	"strings"

// 	"github.com/google/uuid"
// )

// type Outcome int

// const (
// 	Created Outcome = iota
// 	Updated
// 	Unchanged
// )

// type SnapshotInput struct {
// 	TenantID, SourceID uuid.UUID
// 	URI                string
// 	Name               string
// 	MIME               string
// 	Content            []byte
// 	ContentHash        string
// }

// type ObjectStore interface {
// 	Upload(ctx context.Context, key string, body io.Reader, size int64, contentType string) (string, error)
// 	Delete(ctx context.Context, key string) error
// }

// type SQLIngester struct {
// 	db    *sql.DB
// 	store ObjectStore
// }

// func NewSQLIngester(db *sql.DB, store ObjectStore) *SQLIngester {
// 	return &SQLIngester{db: db, store: store}
// }

// func (g *SQLIngester) IngestSnapshot(ctx context.Context, in SnapshotInput) (Outcome, error) {
// 	tx, err := g.db.BeginTx(ctx, nil)
// 	if err != nil {
// 		return 0, err
// 	}
// 	defer tx.Rollback()

// 	name := truncate(in.Name, 200)
// 	var docID uuid.UUID
// 	version := 1
// 	outcome := Created

// 	err = tx.QueryRowContext(ctx, `
// 		SELECT id FROM documents
// 		WHERE tenant_id=$1 AND source_id=$2 AND source_uri=$3 AND deleted_at IS NULL
// 		FOR UPDATE`, in.TenantID, in.SourceID, in.URI).Scan(&docID)
// 	switch {
// 	case errors.Is(err, sql.ErrNoRows):
// 		docID = uuid.New()
// 		if _, err = tx.ExecContext(ctx, `
// 			INSERT INTO documents (id, tenant_id, name, mime_type, status, source_id, source_uri, created_at, updated_at)
// 			VALUES ($1,$2,$3,$4,'pending',$5,$6,now(),now())`,
// 			docID, in.TenantID, name, in.MIME, in.SourceID, in.URI); err != nil {
// 			return 0, err
// 		}
// 	case err != nil:
// 		return 0, err
// 	default:
// 		var latest int
// 		var latestHash, vStatus, jStatus string
// 		err = tx.QueryRowContext(ctx, `
// 			SELECT v.version, v.content_hash, v.status, COALESCE(j.status,'')
// 			FROM document_versions v
// 			LEFT JOIN ingestion_jobs j ON j.document_version_id = v.id
// 			WHERE v.document_id=$1 ORDER BY v.version DESC LIMIT 1`, docID).
// 			Scan(&latest, &latestHash, &vStatus, &jStatus)
// 		if err != nil && !errors.Is(err, sql.ErrNoRows) {
// 			return 0, err
// 		}
// 		// Unchanged = same content AND the last attempt did not fail. If the last ingestion
// 		// failed we deliberately create a fresh version so the page gets retried.
// 		healthy := vStatus == "active" || jStatus == "queued" || jStatus == "processing"
// 		if latestHash == in.ContentHash && healthy {
// 			return Unchanged, nil
// 		}
// 		version = latest + 1
// 		outcome = Updated
// 		if _, err = tx.ExecContext(ctx,
// 			`UPDATE documents SET name=$2, updated_at=now() WHERE id=$1`, docID, name); err != nil {
// 			return 0, err
// 		}
// 	}

// 	verID, jobID := uuid.New(), uuid.New()
// 	key := fmt.Sprintf("tenants/%s/sources/%s/documents/%s/versions/%s/page.json",
// 		in.TenantID, in.SourceID, docID, verID)

// 	// Upload before commit (like UploadDocument); remove the object if the DB work fails.
// 	if _, err = g.store.Upload(ctx, key, bytes.NewReader(in.Content), int64(len(in.Content)), in.MIME); err != nil {
// 		return 0, fmt.Errorf("upload snapshot: %w", err)
// 	}
// 	cleanup := func() { _ = g.store.Delete(context.WithoutCancel(ctx), key) }

// 	if _, err = tx.ExecContext(ctx, `
// 		INSERT INTO document_versions (id, document_id, version, content_hash, storage_key, status, created_at, updated_at)
// 		VALUES ($1,$2,$3,$4,$5,'pending',now(),now())`,
// 		verID, docID, version, in.ContentHash, key); err != nil {
// 		cleanup()
// 		return 0, err
// 	}
// 	if _, err = tx.ExecContext(ctx, `
// 		INSERT INTO ingestion_jobs (id, tenant_id, document_id, document_version_id)
// 		VALUES ($1,$2,$3,$4)`, jobID, in.TenantID, docID, verID); err != nil {
// 		cleanup()
// 		return 0, err
// 	}
// 	payload, _ := json.Marshal(map[string]string{
// 		"job_id": jobID.String(), "document_id": docID.String(), "version_id": verID.String(),
// 	})
// 	if _, err = tx.ExecContext(ctx, `
// 		INSERT INTO ingestion_outbox (id, event_type, aggregate_id, payload, attempts, next_attempt_at, created_at)
// 		VALUES ($1,'ingestion.job.created',$2,$3::jsonb,0,now(),now())`,
// 		uuid.New(), jobID, string(payload)); err != nil {
// 		cleanup()
// 		return 0, err
// 	}
// 	if err = tx.Commit(); err != nil {
// 		cleanup()
// 		return 0, err
// 	}
// 	return outcome, nil
// }

// func truncate(s string, n int) string {
// 	s = strings.TrimSpace(s)
// 	r := []rune(s)
// 	if len(r) <= n {
// 		return s
// 	}
// 	return string(r[:n])
// }

package sources

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/models"
)

type Outcome int

const (
	Created Outcome = iota
	Updated
	Unchanged
)

type SnapshotInput struct {
	TenantID    uuid.UUID
	SourceID    uuid.UUID
	URI         string
	Name        string
	MIME        string
	Content     []byte
	ContentHash string
}

type ObjectStore interface {
	Upload(ctx context.Context, key string, body io.Reader, size int64, contentType string) (string, error)

	Delete(ctx context.Context, key string) error
}

type SQLIngester struct {
	repo  *Repository
	store ObjectStore
}

func NewSQLIngester(repo *Repository, store ObjectStore) *SQLIngester {
	return &SQLIngester{
		repo:  repo,
		store: store,
	}
}

func (g *SQLIngester) IngestSnapshot(ctx context.Context, in SnapshotInput) (Outcome, error) {
	name := truncate(in.Name, 200)
	latest, err := g.repo.peekLatestVersion(ctx, in.TenantID, in.SourceID, in.URI)
	if err != nil {
		return 0, fmt.Errorf("peek latest version: %w", err)
	}
	if latest != nil && isUnchanged(latest, in.ContentHash) {
		return Unchanged, nil
	}

	verID := uuid.New()
	jobID := uuid.New()
	key := fmt.Sprintf("tenants/%s/sources/%s/versions/%s/page.json",
		in.TenantID, in.SourceID, verID)

	if _, err := g.store.Upload(ctx, key, bytes.NewReader(in.Content), int64(len(in.Content)), in.MIME); err != nil {
		return 0, fmt.Errorf("upload snapshot: %w", err)
	}

	outcome, mayBeReferenced, err := g.persist(ctx, in, name, verID, jobID, key)

	if !mayBeReferenced {
		g.deleteObject(ctx, key)
	}
	if err != nil {
		return 0, err
	}
	return outcome, nil
}

func (g *SQLIngester) persist(ctx context.Context, in SnapshotInput, name string, verID, jobID uuid.UUID, key string) (Outcome, bool, error) {
	tx, err := g.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("begin ingestion transaction: %w", err)
	}
	defer tx.Rollback()

	docID, err := g.repo.upsertDocument(ctx, tx, uuid.New(), in, name)
	if err != nil {
		return 0, false, fmt.Errorf("upsert document: %w", err)
	}

	latest, err := g.repo.getLatestVersion(ctx, tx, docID)
	if err != nil {
		return 0, false, fmt.Errorf("get latest document version: %w", err)
	}

	version := 1
	outcome := Created

	// Version == 0 means the document has no versions yet.
	if latest.Version > 0 {
		if isUnchanged(latest, in.ContentHash) {
			if err := tx.Commit(); err != nil {
				return 0, false, fmt.Errorf("commit unchanged snapshot: %w", err)
			}
			return Unchanged, false, nil
		}
		version = latest.Version + 1
		outcome = Updated
	}

	if err = g.repo.createDocumentVersion(ctx, tx, docID, verID, version, in.ContentHash, key); err != nil {
		return 0, false, fmt.Errorf("create document version: %w", err)
	}
	if err = g.repo.createIngestionJob(ctx, tx, jobID, in.TenantID, docID, verID); err != nil {
		return 0, false, fmt.Errorf("create ingestion job: %w", err)
	}

	payload, err := json.Marshal(map[string]string{
		"job_id":      jobID.String(),
		"document_id": docID.String(),
		"version_id":  verID.String(),
	})
	if err != nil {
		return 0, false, fmt.Errorf("marshal outbox payload: %w", err)
	}
	if err := g.repo.createOutboxEvent(ctx, tx, jobID, string(payload)); err != nil {
		return 0, false, fmt.Errorf("create ingestion outbox event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, true, fmt.Errorf("commit snapshot ingestion: %w", err)
	}
	return outcome, true, nil
}

func isUnchanged(v *models.LatestDocumentVersion, hash string) bool {
	healthy := v.Status == "active" || v.JobStatus == "queued" || v.JobStatus == "processing"
	return v.ContentHash == hash && healthy
}

func (g *SQLIngester) deleteObject(ctx context.Context, key string) {
	// Survive request cancellation, but don't hang forever.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = g.store.Delete(cctx, key)
}

func truncate(s string, n int) string {
	runes := []rune(strings.TrimSpace(s))

	if len(runes) <= n {
		return string(runes)
	}

	return string(runes[:n])
}

func isNotFound(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
