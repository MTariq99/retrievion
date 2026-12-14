package embedding

import (
	"context"
	"fmt"
	"time"

	"github.com/mtariq99/retrievion/models"
)

type Provider interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Metadata() models.EmbeddingModelMetadata
}

type ProviderError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("embedding: provider returned HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
}

func (e *ProviderError) Retryable() bool {
	return e.StatusCode == 429 || e.StatusCode >= 500
}
