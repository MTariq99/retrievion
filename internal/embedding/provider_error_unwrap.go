package embedding

import (
	"net/http"

	"github.com/mtariq99/retrievion/internal/errs"
)

func (e *ProviderError) Unwrap() error {
	switch {
	case e.StatusCode == http.StatusTooManyRequests:
		return errs.ErrEmbeddingRateLimited
	case e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden:
		return errs.ErrEmbeddingAuthentication
	case e.StatusCode >= 500:
		return errs.ErrEmbeddingUnavailable
	case e.StatusCode >= 400:
		return errs.ErrEmbeddingInvalidRequest
	}
	return nil
}
