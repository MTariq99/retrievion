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

type DocumentInput struct {
	TenantID    uuid.UUID
	SourceID    uuid.UUID
	URI         string
	Name        string
	MIME        string
	Content     []byte
	ContentHash string
}

// Backward compatibility for the existing web ingestion worker.
type SnapshotInput = DocumentInput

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

func (g *SQLIngester) Ingest(ctx context.Context, in DocumentInput) (Outcome, error) {
	if in.TenantID == uuid.Nil {
		return 0, errors.New("tenant ID cannot be empty")
	}
	if in.SourceID == uuid.Nil {
		return 0, errors.New("source ID cannot be empty")
	}
	if strings.TrimSpace(in.URI) == "" {
		return 0, errors.New("document URI cannot be empty")
	}
	if len(in.Content) == 0 {
		return 0, errors.New("document content cannot be empty")
	}
	if strings.TrimSpace(in.MIME) == "" {
		return 0, errors.New("document MIME type cannot be empty")
	}
	if strings.TrimSpace(in.ContentHash) == "" {
		return 0, errors.New("document content hash cannot be empty")
	}

	name := truncate(in.Name, 200)
	if name == "" {
		name = "Untitled document"
	}

	latest, err := g.repo.peekLatestVersion(
		ctx,
		in.TenantID,
		in.SourceID,
		in.URI,
	)
	if err != nil {
		return 0, fmt.Errorf("peek latest version: %w", err)
	}

	if latest != nil && isUnchanged(latest, in.ContentHash) {
		return Unchanged, nil
	}

	verID := uuid.New()
	jobID := uuid.New()

	key := fmt.Sprintf(
		"tenants/%s/sources/%s/versions/%s/content.json",
		in.TenantID,
		in.SourceID,
		verID,
	)

	if _, err := g.store.Upload(
		ctx,
		key,
		bytes.NewReader(in.Content),
		int64(len(in.Content)),
		in.MIME,
	); err != nil {
		return 0, fmt.Errorf("upload document content: %w", err)
	}

	outcome, mayBeReferenced, err := g.persist(
		ctx,
		in,
		name,
		verID,
		jobID,
		key,
	)

	if !mayBeReferenced {
		g.deleteObject(ctx, key)
	}

	if err != nil {
		return 0, err
	}

	return outcome, nil
}

func (g *SQLIngester) IngestSnapshot(ctx context.Context, in SnapshotInput) (Outcome, error) {
	return g.Ingest(ctx, in)
}

func (g *SQLIngester) persist(ctx context.Context, in DocumentInput, name string, verID, jobID uuid.UUID, key string) (Outcome, bool, error) {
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
