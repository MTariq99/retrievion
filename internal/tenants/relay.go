package tenants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/models"
)

type OutboxRepository interface {
	ClaimOutboxMessages(ctx context.Context, limit int, lease time.Duration) ([]OutboxMessage, error)
	AcknowledgeOutboxMessage(ctx context.Context, id string, claimToken uuid.UUID) error
	RecordOutboxFailure(ctx context.Context, id string, claimToken uuid.UUID, message string, retryAfter time.Duration) error
}

type OutboxRelay struct {
	publisher InvitationPublisher
	repo      OutboxRepository
	batch     int
}

func NewOutboxRelay(
	config *models.Config,
	_ *sql.DB,
	repo *TenantRepository,
	publisher InvitationPublisher,
) *OutboxRelay {
	batch := consts.DefaultOutboxBatch
	if config != nil && config.App.Batch > 0 {
		batch = config.App.Batch
	}

	return &OutboxRelay{
		publisher: publisher,
		repo:      repo,
		batch:     batch,
	}
}

func (r *OutboxRelay) Run(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case <-t.C:
			if err := r.drain(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("outbox drain: %v", err)
			}
		}
	}
}

func (r *OutboxRelay) drain(ctx context.Context) error {
	batch, err := r.repo.ClaimOutboxMessages(ctx, r.batch, consts.OutboxLeaseDuration)
	if err != nil {
		return fmt.Errorf("claim outbox messages: %w", err)
	}

	if len(batch) == 0 {
		return nil
	}

	workerCount := min(consts.OutboxPublishWorkers, len(batch))

	jobs := make(chan OutboxMessage, len(batch))
	results := make(chan error, len(batch))

	for _, item := range batch {
		jobs <- item
	}
	close(jobs)

	for i := 0; i < workerCount; i++ {
		go func() {
			for item := range jobs {
				results <- r.processOutboxMessage(ctx, item)
			}
		}()
	}

	var firstErr error

	for range batch {
		if err := <-results; err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

func (r *OutboxRelay) processOutboxMessage(ctx context.Context, item OutboxMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	publishErr := r.publisher.PublishInvitation(ctx, item.ID, item.Payload)
	if publishErr != nil {
		if err := ctx.Err(); err != nil {
			return err
		}

		secs := 1 << min(max(item.Attempts, 0), 8)
		retryAfter := time.Duration(secs) * time.Second

		if err := r.repo.RecordOutboxFailure(ctx, item.ID, item.ClaimToken, publishErr.Error(), retryAfter); err != nil {
			return fmt.Errorf("record publish failure for outbox message %s: %w (publish error: %v)", item.ID, err, publishErr)
		}

		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := r.repo.AcknowledgeOutboxMessage(ctx, item.ID, item.ClaimToken); err != nil {
		return fmt.Errorf("acknowledge outbox message %s: %w", item.ID, err)
	}

	return nil
}
