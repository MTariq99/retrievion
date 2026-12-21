package ingestion

import (
	"context"
	"encoding/json"
	"fmt"

	"go.uber.org/zap"

	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/storage"
	"github.com/mtariq99/retrievion/models"
)

type Worker struct {
	queue    storage.Queue
	pipeline *Pipeline
	logger   *zap.Logger
}

func NewWorker(queue storage.Queue, pipeline *Pipeline, logger *zap.Logger) *Worker {
	return &Worker{queue: queue, pipeline: pipeline, logger: logger}
}

func (w *Worker) Run(ctx context.Context) error {
	queue, ok := w.queue.(storage.RetryConsumer)
	if !ok {
		return fmt.Errorf("queue does not support retry consumption")
	}

	return queue.ConsumeWithRetry(
		ctx,
		storage.RetryOptions{
			Queue:        consts.IngestionQueueName,
			Exchange:     consts.IngestionExchangeName,
			RetryKey:     consts.IngestionRetryRoutingKey,
			DeadKey:      consts.IngestionDeadLetterRoutingKey,
			DeadExchange: consts.IngestionDeadLetterExchangeName,
			MaxAttempts:  consts.IngestionDeliveryMaxAttempts,
			Concurrency:  1,
		},
		w.handle,
	)
}

func (w *Worker) handle(ctx context.Context, msg []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("ingestion worker panic", zap.Any("recover", r))
			err = fmt.Errorf("ingestion worker panic: %v", r)
		}
	}()

	job, parseErr := ParseJob(msg)
	if parseErr != nil {
		w.logger.Error("invalid ingestion job payload", zap.Error(parseErr))
		return fmt.Errorf("%w: %v", storage.ErrPermanent, parseErr)
	}

	if procErr := w.pipeline.Process(ctx, job); procErr != nil {
		w.logger.Error("ingestion job failed", zap.String("job_id", job.JobID.String()), zap.Error(procErr))
		return procErr
	}

	return nil
}

func ParseJob(body []byte) (models.Job, error) {
	var p models.JobPayload

	if err := json.Unmarshal(body, &p); err != nil {
		return models.Job{}, fmt.Errorf("unmarshal ingestion job: %w", err)
	}

	jobID, err := uuid.Parse(p.JobID)
	if err != nil || jobID == uuid.Nil {
		return models.Job{}, fmt.Errorf("invalid job_id: %q", p.JobID)
	}

	documentID, err := uuid.Parse(p.DocumentID)
	if err != nil || documentID == uuid.Nil {
		return models.Job{}, fmt.Errorf("invalid document_id: %q", p.DocumentID)
	}

	versionID, err := uuid.Parse(p.DocumentVersionID)
	if err != nil || versionID == uuid.Nil {
		return models.Job{}, fmt.Errorf("invalid version_id: %q", p.DocumentVersionID)
	}

	return models.Job{
		JobID:             jobID,
		DocumentID:        documentID,
		DocumentVersionID: versionID,
	}, nil
}
