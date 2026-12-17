package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/models"
	"go.uber.org/zap"
)

type streamingTestProvider struct {
	stream func(context.Context, models.GenerateRequest, func(models.StreamEvent) error) error
}

func (p *streamingTestProvider) Generate(context.Context, models.GenerateRequest) (models.GenerateResponse, error) {
	return models.GenerateResponse{}, errors.New("Generate not implemented")
}

func (p *streamingTestProvider) Stream(
	ctx context.Context,
	req models.GenerateRequest,
	callback func(models.StreamEvent) error,
) error {
	return p.stream(ctx, req, callback)
}

func newStreamingTestService(provider Provider) *Service {
	return NewService(provider, &models.Config{
		LLM: models.LLMConfig{
			Model:       "test-model",
			MaxTokens:   100,
			Temperature: 0.2,
		},
	}, PricePerMillionTokens{}, zap.NewNop())
}

func collectStream(t *testing.T, ch <-chan models.StreamEvent) []models.StreamEvent {
	t.Helper()

	var events []models.StreamEvent
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()

	for {
		select {
		case event, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, event)
		case <-timer.C:
			t.Fatal("stream did not terminate")
			return nil
		}
	}
}

func TestStreamErrorBeforeFirstToken(t *testing.T) {
	expectedErr := errors.New("provider unavailable")

	provider := &streamingTestProvider{
		stream: func(
			_ context.Context,
			_ models.GenerateRequest,
			_ func(models.StreamEvent) error,
		) error {
			return expectedErr
		},
	}

	events := collectStream(t, newStreamingTestService(provider).Stream(context.Background(), "test"))

	if len(events) != 1 {
		t.Fatalf("expected one error event, got %d", len(events))
	}
	if events[0].Type != consts.StreamEventError {
		t.Fatalf("expected error event, got %q", events[0].Type)
	}
	if !errors.Is(events[0].Err, expectedErr) {
		t.Fatalf("expected wrapped provider error, got %v", events[0].Err)
	}
}

func TestStreamErrorAfterTokens(t *testing.T) {
	expectedErr := errors.New("connection interrupted")

	provider := &streamingTestProvider{
		stream: func(
			_ context.Context,
			_ models.GenerateRequest,
			callback func(models.StreamEvent) error,
		) error {
			if err := callback(models.StreamEvent{
				Type:    consts.StreamEventToken,
				Content: "partial ",
			}); err != nil {
				return err
			}

			if err := callback(models.StreamEvent{
				Type:    consts.StreamEventToken,
				Content: "answer",
			}); err != nil {
				return err
			}

			return expectedErr
		},
	}

	events := collectStream(t, newStreamingTestService(provider).Stream(context.Background(), "test"))

	if len(events) != 3 {
		t.Fatalf("expected two token events and one error event, got %d", len(events))
	}

	if events[0].Content != "partial " || events[1].Content != "answer" {
		t.Fatalf("unexpected token events: %+v", events[:2])
	}

	if events[2].Type != consts.StreamEventError {
		t.Fatalf("expected terminal error event, got %q", events[2].Type)
	}

	if !errors.Is(events[2].Err, expectedErr) {
		t.Fatalf("expected wrapped provider error, got %v", events[2].Err)
	}
}

func TestStreamProviderErrorEventIsTerminal(t *testing.T) {
	expectedErr := errors.New("malformed provider chunk")

	provider := &streamingTestProvider{
		stream: func(
			_ context.Context,
			_ models.GenerateRequest,
			callback func(models.StreamEvent) error,
		) error {
			return callback(models.StreamEvent{
				Type: consts.StreamEventError,
				Err:  expectedErr,
			})
		},
	}

	events := collectStream(t, newStreamingTestService(provider).Stream(context.Background(), "test"))

	if len(events) != 1 {
		t.Fatalf("expected one terminal error event, got %d", len(events))
	}

	if events[0].Type != consts.StreamEventError {
		t.Fatalf("expected error event, got %q", events[0].Type)
	}

	if events[0].Err == nil || !strings.Contains(events[0].Err.Error(), expectedErr.Error()) {
		t.Fatalf("expected malformed chunk error, got %v", events[0].Err)
	}
}

func TestStreamSuccessfulCompletion(t *testing.T) {
	provider := &streamingTestProvider{
		stream: func(
			_ context.Context,
			_ models.GenerateRequest,
			callback func(models.StreamEvent) error,
		) error {
			if err := callback(models.StreamEvent{
				Type:    consts.StreamEventToken,
				Content: "complete answer",
			}); err != nil {
				return err
			}

			return callback(models.StreamEvent{
				Type: consts.StreamEventDone,
			})
		},
	}

	events := collectStream(t, newStreamingTestService(provider).Stream(context.Background(), "test"))

	if len(events) != 2 {
		t.Fatalf("expected token and completion events, got %d", len(events))
	}

	if events[0].Type != consts.StreamEventToken {
		t.Fatalf("expected token event, got %q", events[0].Type)
	}

	if events[1].Type != consts.StreamEventDone {
		t.Fatalf("expected completion event, got %q", events[1].Type)
	}
}
