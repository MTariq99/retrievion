package ingestion

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/pkg/objectstorage"
	"github.com/mtariq99/retrievion/pkg/tracing"
	otelattribute "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type EmbeddingProvider interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

type Pipeline struct {
	repo     *Repository
	storage  objectstorage.Storage
	parser   Parser
	chunker  Chunker
	embedder EmbeddingProvider
	logger   *zap.Logger
}

func NewPipeline(repo *Repository, storage objectstorage.Storage, parser Parser, chunker Chunker, embedder EmbeddingProvider, logger *zap.Logger) *Pipeline {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Pipeline{repo: repo, storage: storage, parser: parser, chunker: chunker, embedder: embedder, logger: logger}
}

func (p *Pipeline) Process(ctx context.Context, job models.Job) error {
	ctx, span := tracing.StartSpan(ctx, "ingestion.process", otelattribute.String("job.id", job.JobID.String()), otelattribute.String("document.id", job.DocumentID.String()))
	defer span.End()

	attempt, err := p.repo.MarkJobProcessing(ctx, job.JobID)
	if err != nil {
		if errors.Is(err, errs.ErrJobNotClaimable) {
			return nil
		}
		return fmt.Errorf("%w: mark job processing: %w", errs.ErrRetryableDelivery, err)
	}

	job.Attempt = attempt
	span.SetAttributes(otelattribute.Int("job.attempt", attempt))

	version, err := p.repo.GetVersionForIngestion(ctx, job.DocumentVersionID)
	if err != nil {
		return p.fail(ctx, job, fmt.Errorf("load version: %w", err))
	}
	tenantID := version.TenantID

	dctx, end := stage(ctx, "ingestion.download")
	obj, err := p.storage.Download(dctx, version.StorageKey)
	end(err)
	if err != nil {
		return p.fail(ctx, job, fmt.Errorf("download object: %w", err))
	}
	defer obj.Close()

	pctx, end := stage(ctx, "ingestion.parse")
	parsed, err := p.parser.Parse(pctx, obj, version.MimeType)
	end(err)
	if err != nil {
		return p.fail(ctx, job, fmt.Errorf("parse document: %w", err))
	}
	for _, w := range parsed.Warnings {
		p.logger.Warn("document parsed with warnings", zap.String("job_id", job.JobID.String()), zap.String("warning", w))
	}

	cctx, end := stage(ctx, "ingestion.chunk")
	chunks, err := p.chunker.Chunk(cctx, parsed, job.DocumentVersionID)
	end(err)
	if err != nil {
		return p.fail(ctx, job, fmt.Errorf("chunk document: %w", err))
	}

	var texts []string
	var textChunkIDs []uuid.UUID
	for _, c := range chunks {
		if c.IsParent {
			continue
		}
		texts = append(texts, c.Content)
		textChunkIDs = append(textChunkIDs, c.ID)
	}

	embeddings := make(map[uuid.UUID][]float32, len(texts))
	if len(texts) > 0 {
		ectx, end := stage(ctx, "ingestion.embed")
		vectors, err := p.embedder.Embed(ectx, texts)
		if err == nil && len(vectors) != len(texts) {
			err = fmt.Errorf("embedding count mismatch: got %d, want %d", len(vectors), len(texts))
		}
		end(err)
		if err != nil {
			return p.fail(ctx, job, fmt.Errorf("generate embeddings: %w", err))
		}
		for i, id := range textChunkIDs {
			embeddings[id] = vectors[i]
		}
	}

	sctx, end := stage(ctx, "ingestion.store_chunks")
	err = p.repo.StoreChunks(sctx, tenantID, version.DocumentID, chunks, embeddings)
	end(err)
	if err != nil {
		return p.fail(ctx, job, fmt.Errorf("store chunks: %w", err))
	}

	actx, end := stage(ctx, "ingestion.activate_version")
	err = p.repo.ActivateVersion(actx, job.JobID, job.DocumentID, job.DocumentVersionID, job.Attempt)
	end(err)
	if err != nil {
		return p.fail(ctx, job, fmt.Errorf("activate version: %w", err))
	}

	if err := p.repo.MarkJobCompleted(ctx, job.JobID, job.Attempt); err != nil {
		return p.fail(ctx, job, fmt.Errorf("mark job completed: %w", err))
	}

	span.SetAttributes(otelattribute.String("ingestion.outcome", "completed"))
	return nil
}

func stage(ctx context.Context, name string) (context.Context, func(error)) {
	ctx, span := tracing.StartSpan(ctx, name)
	return ctx, func(err error) {
		if err != nil {
			tracing.RecordSpanFailure(span, err, name+" failed")
		}
		span.End()
	}
}

func (p *Pipeline) fail(ctx context.Context, job models.Job, cause error) error {
	span := trace.SpanFromContext(ctx)

	tracing.RecordSpanFailure(span, cause, "ingestion processing failed")

	// Bookkeeping must survive cancellation.
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if isPermanentIngestionError(cause) || job.Attempt >= consts.IngestionMaxAttempts {
		span.SetAttributes(otelattribute.String("ingestion.outcome", "failed"))

		if markErr := p.repo.MarkJobFailed(bctx, job.JobID, job.Attempt, cause); markErr != nil {
			span.RecordError(markErr)
			return fmt.Errorf("%w (also failed to record failure: %v)", cause, markErr)
		}

		return cause
	}

	delay := retryDelay(job.Attempt)

	if err := p.repo.ScheduleRetry(bctx, job, cause, delay); err != nil {
		span.RecordError(err)
		span.SetAttributes(otelattribute.String("ingestion.outcome", "retry_scheduling_failed"))

		return fmt.Errorf("%w (also failed to schedule retry: %v)", cause, err)
	}

	span.SetAttributes(otelattribute.String("ingestion.outcome", "retry_scheduled"), otelattribute.Int64("ingestion.retry_delay_ms", delay.Milliseconds()))

	p.logger.Warn("ingestion job scheduled for retry", zap.String("job_id", job.JobID.String()), zap.Int("attempt", job.Attempt), zap.Duration("delay", delay), zap.Error(cause))

	return nil
}

func retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := consts.IngestionRetryBaseDelay << (attempt - 1)
	if d > consts.IngestionRetryMaxDelay || d <= 0 {
		d = consts.IngestionRetryMaxDelay
	}
	return d + time.Duration(rand.Int63n(int64(d)/5))
}

func isPermanentIngestionError(err error) bool {
	if err == nil {
		return false
	}

	return errors.Is(err, errs.ErrPermanent) ||
		errors.Is(err, errs.ErrDocumentEmpty) ||
		errors.Is(err, errs.ErrDocumentCorrupt) ||
		errors.Is(err, errs.ErrUnsupportedFileType) ||
		errors.Is(err, errs.ErrDocumentTooLarge)
}
