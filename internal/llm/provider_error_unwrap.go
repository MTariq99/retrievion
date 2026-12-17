package llm

import (
	"net/http"

	"github.com/mtariq99/retrievion/internal/errs"
)

// Unwrap lets errors.Is find the errs sentinels, so errs.HTTPStatus maps them.
func (e *ProviderError) Unwrap() error {
	switch {
	case e.StatusCode == http.StatusTooManyRequests:
		return errs.ErrLLMRateLimited
	case e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden:
		return errs.ErrLLMAuthentication
	case e.StatusCode >= 500:
		return errs.ErrLLMUnavailable
	case e.StatusCode >= 400:
		return errs.ErrLLMInvalidRequest
	}
	return nil
}
