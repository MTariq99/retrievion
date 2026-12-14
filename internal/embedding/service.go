package embedding

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"time"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
	"go.uber.org/zap"
)

type Service struct {
	provider Provider
	logger   *zap.Logger
}

func NewService(provider Provider, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{
		provider: provider,
		logger:   logger,
	}
}

func (s *Service) Metadata() models.EmbeddingModelMetadata {
	return s.provider.Metadata()
}

func (s *Service) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, errs.ErrEmptyInput
	}

	vectors := make([][]float32, 0, len(texts))

	for start := 0; start < len(texts); start += consts.ServiceBatchCap {
		end := start + consts.ServiceBatchCap
		if end > len(texts) {
			end = len(texts)
		}
		batch := texts[start:end]

		batchVectors, err := s.embedWithRetry(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("embed batch [%d:%d]: %w", start, end, err)
		}

		if len(batchVectors) != len(batch) {
			return nil, fmt.Errorf(
				"embedding provider returned %d vectors for %d texts",
				len(batchVectors),
				len(batch),
			)
		}

		vectors = append(vectors, batchVectors...)
	}

	if len(vectors) != len(texts) {
		return nil, errs.ErrDimensionMismatch
	}

	return vectors, nil
}

func (s *Service) embedWithRetry(ctx context.Context, batch []string) ([][]float32, error) {
	var lastErr error

	for attempt := 0; attempt <= consts.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := backoffWithJitter(attempt)

			var provErr *ProviderError
			if errors.As(lastErr, &provErr) && provErr.RetryAfter > 0 {
				jitter := time.Duration(rand.Float64() * 0.2 * float64(provErr.RetryAfter))

				delay = provErr.RetryAfter + jitter
			}
			fields := []zap.Field{
				zap.String("provider", "gemini"),
				zap.Int("attempt", attempt),
				zap.Duration("delay", delay),
			}

			if errors.As(lastErr, &provErr) {
				fields = append(fields, zap.Int("http_status", provErr.StatusCode), zap.String("error_code", provErr.Code), zap.String("error_message", provErr.Message), zap.Bool("retryable", provErr.Retryable()), zap.Duration("server_retry_after", provErr.RetryAfter))
			} else {
				fields = append(fields, zap.String("error_category", errorCategory(lastErr)))
			}

			s.logger.Warn("retrying embedding request", fields...)

			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}

		start := time.Now()
		vectors, err := s.provider.Embed(ctx, batch)
		duration := time.Since(start)

		if err == nil {
			s.logger.Debug("embedding batch succeeded", zap.Int("batch_size", len(batch)), zap.Duration("duration", duration))
			return vectors, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		lastErr = err

		var provErr *ProviderError
		if errors.As(err, &provErr) && !provErr.Retryable() {
			return nil, err
		}
	}

	return nil, fmt.Errorf("embedding failed after %d attempts: %w", consts.MaxRetries+1, lastErr)
}

func backoffWithJitter(attempt int) time.Duration {
	backoff := float64(consts.BaseBackoff) * math.Pow(2, float64(attempt-1))
	if backoff > float64(consts.MaxBackoff) {
		backoff = float64(consts.MaxBackoff)
	}
	jitter := backoff * (0.5 + rand.Float64()*0.5) // 50–100% of computed backoff
	return time.Duration(jitter)
}

func errorCategory(err error) string {
	if errors.Is(err, context.Canceled) {
		return "context_canceled"
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "context_deadline_exceeded"
	}

	var provErr *ProviderError
	if errors.As(err, &provErr) {
		return "provider_error"
	}

	return "unknown"
}
