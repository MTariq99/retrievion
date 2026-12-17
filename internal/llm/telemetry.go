package llm

import (
	"context"
	"errors"
	"time"

	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/pkg/metrics"
)

const providerName = "gemini"

// ObserveCall records Prometheus metrics for one provider call (one attempt).
func ObserveCall(model string, usage models.TokenUsage, d time.Duration, costUSD float64, err error) {
	status := "success"
	if err != nil {
		status = "error"
		metrics.LLMErrorsTotal.WithLabelValues(model, ErrorType(err)).Inc()
	}
	metrics.LLMRequestsTotal.WithLabelValues(model, providerName, status).Inc()
	metrics.LLMLatencySeconds.WithLabelValues(model).Observe(d.Seconds())

	if err == nil {
		metrics.TokensInputTotal.WithLabelValues(model).Add(float64(usage.PromptTokens))
		metrics.TokensOutputTotal.WithLabelValues(model).Add(float64(usage.CompletionTokens))
		metrics.CostTotal.WithLabelValues(model).Add(costUSD)
	}
}

func ObserveTTFT(model string, d time.Duration) {
	metrics.TimeToFirstTokenSeconds.WithLabelValues(model).Observe(d.Seconds())
}

// ErrorType maps an error to a small, fixed set of label values.
func ErrorType(err error) string {
	var pe *ProviderError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errs.ErrLLMRateLimited):
		return "rate_limit"
	case errors.As(err, &pe):
		switch {
		case pe.StatusCode == 429:
			return "rate_limit"
		case pe.ContextLengthExceeded():
			return "context_length"
		case pe.StatusCode == 401 || pe.StatusCode == 403:
			return "auth"
		case pe.StatusCode >= 500:
			return "unavailable"
		default:
			return "invalid_request"
		}
	}
	return "other"
}
