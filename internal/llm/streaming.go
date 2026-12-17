package llm

import (
	"context"
	"fmt"
	"time"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/models"
	"go.uber.org/zap"
)

func (s *Service) Stream(ctx context.Context, prompt string) <-chan models.StreamEvent {
	out := make(chan models.StreamEvent)

	go func() {
		defer close(out)

		start := time.Now()
		callCtx, cancel := context.WithTimeout(ctx, consts.LLMStreamCallTimeout)
		defer cancel()

		req := models.GenerateRequest{
			Prompt:      prompt,
			MaxTokens:   s.config.LLM.MaxTokens,
			Temperature: s.config.LLM.Temperature,
		}

		var usage models.TokenUsage

		err := s.provider.Stream(callCtx, req, func(ev models.StreamEvent) error {
			if ev.Usage != nil {
				usage = *ev.Usage
			}

			if ev.Type == consts.StreamEventError {
				if ev.Err == nil {
					return fmt.Errorf("provider reported a stream error")
				}
				return ev.Err
			}

			select {
			case out <- ev:
				return nil
			case <-callCtx.Done():
				return callCtx.Err()
			}
		})

		duration := time.Since(start)
		cost := 0.0

		if err == nil {
			cost = s.estimateCost(usage)
		}

		ObserveCall(s.config.LLM.Model, usage, duration, cost, err)

		if err == nil {
			return
		}

		if ctx.Err() != nil {
			return
		}

		s.logger.Error("llm stream failed", zap.Error(err))

		select {
		case out <- models.StreamEvent{
			Type:      consts.StreamEventError,
			Err:       fmt.Errorf("stream failed: %w", err),
			Timestamp: time.Now(),
		}:
		case <-ctx.Done():
		}
	}()

	return out
}
