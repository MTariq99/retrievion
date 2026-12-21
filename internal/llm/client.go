package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/internal/storage"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/pkg/metrics"
	"github.com/mtariq99/retrievion/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/time/rate"
)

type Client struct {
	apiKey        string
	httpClient    *http.Client
	GenerateURL   string
	StreamURL     string
	redisClient   *storage.RedisClient
	limiter       *rate.Limiter
	model         string
	thinkingLevel string
}

func NewClient(cfg *models.Config, redisC *storage.RedisClient) (*Client, error) {
	key := cfg.LLM.GeminiAPIKey
	if key == "" {
		return nil, fmt.Errorf("llm: GEMINI_API_KEY is required")
	}
	gurl := cfg.LLM.GenerateURL
	if gurl == "" {
		return nil, fmt.Errorf("llm: GENERATEURL is required")
	}
	streamURL := cfg.LLM.StreamURL
	if streamURL == "" {
		return nil, fmt.Errorf("llm: STREAMURL is required")
	}

	return &Client{
		apiKey:        key,
		httpClient:    &http.Client{Timeout: 60 * time.Second},
		GenerateURL:   gurl,
		StreamURL:     streamURL,
		redisClient:   redisC,
		limiter:       newLimiter(cfg.LLM.RequestsPerMinute, cfg.LLM.RequestBurst),
		model:         cfg.LLM.Model,
		thinkingLevel: cfg.LLM.ThinkingLevel,
	}, nil
}

// thinkingConfig returns nil when no level is configured, so the field is omitted
// and the model default applies (MINIMAL for gemini-3.5-flash-lite).
func (c *Client) thinkingConfig() *geminiThinkingConfig {
	if c.thinkingLevel == "" {
		return nil
	}
	return &geminiThinkingConfig{ThinkingLevel: strings.ToUpper(c.thinkingLevel)}
}

func (c *Client) Generate(ctx context.Context, req models.GenerateRequest) (models.GenerateResponse, error) {
	result, err := c.doGenerate(ctx, req.Prompt, req.MaxTokens, req.Temperature)
	if err != nil {
		return models.GenerateResponse{}, err
	}
	return models.GenerateResponse{
		Text: result.Text,
		Usage: models.TokenUsage{
			PromptTokens:     result.PromptTokens,
			CompletionTokens: result.CompletionTokens,
			TotalTokens:      result.TotalTokens,
		},
	}, nil
}

func (c *Client) doGenerate(ctx context.Context, prompt string, maxTokens int, temperature float64) (result *geminiResult, retErr error) {
	ctx, span := tracing.StartSpan(ctx, "llm.generate", attribute.String("llm.provider", "gemini"), attribute.String("llm.model", c.model))
	defer func() {
		if retErr != nil {
			tracing.RecordSpanFailure(span, retErr, "LLM generation failed")
		}
		span.End()
	}()

	reqBody := geminiRequest{
		Contents: []geminiContent{
			{Parts: []geminiPart{{Text: prompt}}},
		},
		GenerationConfig: geminiGenerationConfig{
			MaxOutputTokens: maxTokens,
			Temperature:     temperature,
			ThinkingConfig:  c.thinkingConfig(),
		},
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("gemini: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GenerateURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("gemini: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	if err := c.waitForRequestSlot(ctx); err != nil {
		return nil, fmt.Errorf("gemini: wait for request slot: %w", err)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini: http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, providerErrorFromResponse(resp)
	}

	var gemResp geminiResponse
	if err := json.NewDecoder(resp.Body).Decode(&gemResp); err != nil {
		return nil, fmt.Errorf("gemini: decode response: %w", err)
	}

	if len(gemResp.Candidates) == 0 || len(gemResp.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("gemini: empty response")
	}

	return &geminiResult{
		Text:             gemResp.Candidates[0].Content.Parts[0].Text,
		PromptTokens:     gemResp.UsageMetadata.PromptTokenCount,
		CompletionTokens: gemResp.UsageMetadata.CandidatesTokenCount,
		TotalTokens:      gemResp.UsageMetadata.TotalTokenCount,
	}, nil
}

func (c *Client) Stream(ctx context.Context, req models.GenerateRequest, callback func(models.StreamEvent) error) (retErr error) {
	ctx, span := tracing.StartSpan(ctx, "llm.stream", attribute.String("llm.provider", "gemini"), attribute.String("llm.model", c.model))
	defer func() {
		if retErr != nil {
			tracing.RecordSpanFailure(span, retErr, "LLM streaming failed")
		}
		span.End()
	}()

	reqBody := geminiRequest{
		Contents: []geminiContent{
			{Parts: []geminiPart{{Text: req.Prompt}}},
		},
		GenerationConfig: geminiGenerationConfig{
			MaxOutputTokens: req.MaxTokens,
			Temperature:     req.Temperature,
			ThinkingConfig:  c.thinkingConfig(),
		},
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("gemini: marshal request: %w", err)
	}

	// The API key goes in a header, not the URL: a failed request's error text
	// includes the URL, which would leak the key into logs and Sentry.
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.StreamURL+"?alt=sse", bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("gemini: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	if err := c.waitForRequestSlot(ctx); err != nil {
		return fmt.Errorf("gemini: wait for request slot: %w", err)
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("gemini: http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return providerErrorFromResponse(resp)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var usage models.TokenUsage

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "" {
			continue
		}

		var chunk geminiResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			if cbErr := callback(models.StreamEvent{Type: consts.StreamEventError, Err: fmt.Errorf("decode chunk: %w", err), Timestamp: time.Now()}); cbErr != nil {
				return cbErr
			}
			continue
		}

		if chunk.UsageMetadata.TotalTokenCount > 0 {
			usage = models.TokenUsage{
				PromptTokens:     chunk.UsageMetadata.PromptTokenCount,
				CompletionTokens: chunk.UsageMetadata.CandidatesTokenCount,
				TotalTokens:      chunk.UsageMetadata.TotalTokenCount,
			}
		}

		if len(chunk.Candidates) == 0 || len(chunk.Candidates[0].Content.Parts) == 0 {
			continue
		}

		text := chunk.Candidates[0].Content.Parts[0].Text
		if text == "" {
			continue
		}

		if err := callback(models.StreamEvent{Type: consts.StreamEventToken, Content: text, Timestamp: time.Now()}); err != nil {
			return err
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("gemini: read stream: %w", err)
	}

	return callback(models.StreamEvent{Type: consts.StreamEventDone, Usage: &usage, Timestamp: time.Now()})
}

type ProviderError struct {
	StatusCode int
	Status     string
	Message    string
	Body       string
	RetryAfter time.Duration
}

func (e *ProviderError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("gemini: status=%d message=%s", e.StatusCode, e.Message)
	}

	if e.Status != "" {
		return fmt.Sprintf("gemini: status=%d status=%s", e.StatusCode, e.Status)
	}

	return fmt.Sprintf("gemini: unexpected status %d", e.StatusCode)
}

func (e *ProviderError) ContextLengthExceeded() bool {
	message := strings.ToLower(e.Message + " " + e.Status + " " + e.Body)

	return strings.Contains(message, "context length") || strings.Contains(message, "context window") || strings.Contains(message, "maximum context") || strings.Contains(message, "too many tokens") || strings.Contains(message, "input token") || strings.Contains(message, "token limit")
}

func IsDailyQuotaExceeded(err error) bool {
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		return false
	}

	message := strings.ToLower(providerErr.Message + " " + providerErr.Body)
	return strings.Contains(message, "per day limit exceeded") ||
		strings.Contains(message, "requests per day") ||
		strings.Contains(message, "generate_content_free_tier_requests")
}

func (e *ProviderError) Retryable() bool {
	message := strings.ToLower(e.Message + " " + e.Body)

	if strings.Contains(message, "per day limit exceeded") || strings.Contains(message, "requests per day") || strings.Contains(message, "generate_content_free_tier_requests") {
		return false
	}

	return e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode >= 500
}

func (c *Client) GenerateStructured(ctx context.Context, prompt string, schema map[string]interface{}) (result string, retErr error) {
	ctx, span := tracing.StartSpan(ctx, "llm.generate_structured", attribute.String("llm.provider", "gemini"), attribute.String("llm.model", c.model))

	start := time.Now()
	var usage models.TokenUsage
	var finishReason string

	defer func() {
		duration := time.Since(start)
		ObserveCallWithoutCost(c.model, usage, duration, retErr)
		tracing.RecordLLMSpanAttributes(span, c.model, "gemini", usage.PromptTokens, usage.CompletionTokens, duration.Milliseconds(), finishReason)

		if retErr != nil {
			tracing.RecordSpanFailure(span, retErr, "structured LLM generation failed")
		}

		span.End()
	}()

	reqBody := geminiRequest{
		Contents: []geminiContent{
			{Parts: []geminiPart{{Text: prompt}}},
		},
		GenerationConfig: geminiGenerationConfig{
			MaxOutputTokens:  2048,
			Temperature:      0.0,
			ResponseMimeType: "application/json",
			ResponseSchema:   schema,
			ThinkingConfig:   c.thinkingConfig(),
		},
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("gemini: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GenerateURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("gemini: create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	if err := c.waitForRequestSlot(ctx); err != nil {
		return "", fmt.Errorf("gemini: wait for request slot: %w", err)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("gemini: http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", providerErrorFromResponse(resp)
	}

	var gemResp geminiResponse
	if err := json.NewDecoder(resp.Body).Decode(&gemResp); err != nil {
		return "", fmt.Errorf("gemini: decode response: %w", err)
	}

	usage = models.TokenUsage{
		PromptTokens:     int(gemResp.UsageMetadata.PromptTokenCount),
		CompletionTokens: int(gemResp.UsageMetadata.CandidatesTokenCount),
		TotalTokens:      int(gemResp.UsageMetadata.TotalTokenCount),
	}

	if len(gemResp.Candidates) == 0 {
		return "", fmt.Errorf("gemini: empty response")
	}

	candidate := gemResp.Candidates[0]
	finishReason = ""

	if len(candidate.Content.Parts) == 0 {
		return "", fmt.Errorf("gemini: empty response")
	}

	return candidate.Content.Parts[0].Text, nil
}

var retryAfterPattern = regexp.MustCompile(
	`(?i)retry in\s+([0-9]+(?:\.[0-9]+)?)\s*(ns|us|µs|ms|s|m|h)`,
)

const maxQueueWait = 30 * time.Second

func newLimiter(rpm, burst int) *rate.Limiter {
	if rpm <= 0 {
		rpm = 5
	}
	if burst <= 0 {
		burst = 1
	}
	return rate.NewLimiter(rate.Limit(float64(rpm)/60.0), burst)
}

func (c *Client) waitForRequestSlot(ctx context.Context) error {
	wctx, cancel := context.WithTimeout(ctx, maxQueueWait)
	defer cancel()

	if err := c.limiter.Wait(wctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: waited too long for an LLM request slot", errs.ErrLLMRateLimited)
	}
	return nil
}

func providerErrorFromResponse(resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("gemini: read error response (HTTP %d): %w", resp.StatusCode, err)
	}

	var payload struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)

	providerErr := &ProviderError{
		StatusCode: resp.StatusCode,
		Status:     payload.Error.Status,
		Message:    payload.Error.Message,
		Body:       string(body),
	}

	if match := retryAfterPattern.FindStringSubmatch(providerErr.Message); len(match) == 3 {
		if delay, err := time.ParseDuration(match[1] + match[2]); err == nil {
			providerErr.RetryAfter = delay
		}
	}

	return providerErr
}

func ObserveCallWithoutCost(model string, usage models.TokenUsage, d time.Duration, err error) {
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
	}
}
