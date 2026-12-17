package chat

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/citation"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/conversation"
	"github.com/mtariq99/retrievion/internal/embedding"
	"github.com/mtariq99/retrievion/internal/llm"
	"github.com/mtariq99/retrievion/internal/prompt"
	"github.com/mtariq99/retrievion/internal/retrieval"
	"github.com/mtariq99/retrievion/internal/tokenizer"
	"github.com/mtariq99/retrievion/models"
)

type chatMutator interface {
	CreateMessage(ctx context.Context, userID, tenantID, conversationID uuid.UUID, role consts.MessageRole, content string) (*models.Message, error)
	CreateMessageSources(ctx context.Context, userID, tenantID, messageID uuid.UUID, sources []models.MessageSource) error
}

type chatReader interface {
	GetMessages(ctx context.Context, conversationID uuid.UUID, limit int) ([]*models.Message, error)
}

type Service struct {
	chatMutator         chatMutator
	chatReader          chatReader
	conversationService *conversation.Service
	retrieval           *retrieval.Service
	prompt              *prompt.Builder
	citation            *citation.Service
	embedding           *embedding.Service
	llm                 *llm.Service
	logger              *zap.Logger
	config              *models.Config
	tokenizer           tokenizer.Counter
}

func NewService(repo *Repository, conversationService *conversation.Service, retrieval *retrieval.Service, promptBuilder *prompt.Builder, citationService *citation.Service, embeddingService *embedding.Service, llmService *llm.Service, logger *zap.Logger, config *models.Config, tokenizer tokenizer.Counter) *Service {
	return &Service{
		chatMutator:         repo,
		chatReader:          repo,
		conversationService: conversationService,
		retrieval:           retrieval,
		prompt:              promptBuilder,
		citation:            citationService,
		embedding:           embeddingService,
		llm:                 llmService,
		logger:              logger,
		config:              config,
		tokenizer:           tokenizer,
	}
}

type generateFunc func(ctx context.Context, req models.GenerateRequest) (string, error)

func (s *Service) Chat(ctx context.Context, userID, tenantID uuid.UUID, req *models.ChatRequest) (*models.ChatResponse, error) {
	return s.respond(ctx, userID, tenantID, req, func(ctx context.Context, gr models.GenerateRequest) (string, error) {
		result, err := s.llm.Generate(ctx, gr)
		if err != nil {
			return "", fmt.Errorf("generate answer: %w", err)
		}
		return result.Text, nil
	})
}

func (s *Service) StreamChat(ctx context.Context, userID, tenantID uuid.UUID, req *models.ChatRequest, onToken func(string) error) (*models.ChatResponse, error) {
	return s.respond(ctx, userID, tenantID, req, func(ctx context.Context, gr models.GenerateRequest) (string, error) {
		var answer strings.Builder
		for event := range s.llm.Stream(ctx, gr.Prompt) {
			if event.Err != nil {
				return "", fmt.Errorf("LLM stream: %w", event.Err)
			}
			if event.Content == "" {
				continue
			}
			answer.WriteString(event.Content)
			if onToken != nil {
				if err := onToken(event.Content); err != nil {
					return "", fmt.Errorf("send token: %w", err)
				}
			}
		}
		return answer.String(), nil
	})
}

func (s *Service) respond(ctx context.Context, userID, tenantID uuid.UUID, req *models.ChatRequest, generate generateFunc) (*models.ChatResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("chat request is required")
	}
	if userID == uuid.Nil {
		return nil, fmt.Errorf("user ID is required")
	}
	if tenantID == uuid.Nil {
		return nil, fmt.Errorf("tenant ID is required")
	}
	if req.ConversationID == uuid.Nil {
		return nil, fmt.Errorf("conversation ID is required")
	}
	query := strings.TrimSpace(req.Message)
	if query == "" {
		return nil, fmt.Errorf("message is required")
	}

	conv, err := s.conversationService.GetConversation(ctx, userID, tenantID, req.ConversationID)
	if err != nil {
		return nil, fmt.Errorf("get conversation: %w", err)
	}

	history, err := s.loadHistory(ctx, req.ConversationID)
	if err != nil {
		s.logger.Warn("conversation history unavailable; continuing without it", zap.Error(err))
		history = ""
	}

	if _, err := s.chatMutator.CreateMessage(ctx, userID, tenantID, req.ConversationID, consts.MessageRoleUser, req.Message); err != nil {
		return nil, fmt.Errorf("save user message: %w", err)
	}

	searchQuery := query
	if history != "" {
		searchQuery = s.rewriteQuery(ctx, query, history)
	}

	embeddings, err := s.embedding.Embed(ctx, []string{searchQuery})
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	if len(embeddings) == 0 {
		return nil, fmt.Errorf("embedding provider returned no embedding")
	}

	results, err := s.retrieval.Retrieve(ctx, models.RetrievalQuery{
		TenantID:       tenantID,
		UserID:         userID,
		Query:          searchQuery,
		QueryEmbedding: embeddings[0],
	})
	if err != nil {
		return nil, fmt.Errorf("retrieve context: %w", err)
	}

	contextText := s.buildBoundedContext(conv, history+"\n"+query, results)

	generateRequest, err := s.prompt.BuildWithHistory(conv, history, query, contextText)
	if err != nil {
		return nil, fmt.Errorf("build prompt: %w", err)
	}

	answer, err := generate(ctx, generateRequest)
	if err != nil {
		return nil, err
	}
	if answer == "" {
		return nil, fmt.Errorf("LLM returned an empty response")
	}

	sources, messageSources, err := s.citation.Resolve(ctx, answer, results)
	if err != nil {
		return nil, fmt.Errorf("resolve citations: %w", err)
	}

	assistantMessage, err := s.chatMutator.CreateMessage(ctx, userID, tenantID, req.ConversationID, consts.MessageRoleAssistant, answer)
	if err != nil {
		return nil, fmt.Errorf("save assistant message: %w", err)
	}
	for i := range messageSources {
		messageSources[i].MessageID = assistantMessage.ID
	}
	if err := s.chatMutator.CreateMessageSources(ctx, userID, tenantID, assistantMessage.ID, messageSources); err != nil {
		return nil, fmt.Errorf("save message sources: %w", err)
	}

	return &models.ChatResponse{
		ConversationID: req.ConversationID,
		MessageID:      assistantMessage.ID,
		Answer:         answer,
		Sources:        sources,
	}, nil
}

func (s *Service) buildBoundedContext(conv *models.Conversation, query string, results []models.RetrievedChunk) string {
	overhead := s.prompt.SystemPromptTokens()

	if conv.Summary != nil {
		overhead += s.tokenizer.Count(*conv.Summary)
	}

	overhead += s.tokenizer.Count(query)

	maxContextTokens := s.config.LLM.MaxContextTokens - overhead
	if maxContextTokens < 0 {
		maxContextTokens = 0
	}

	contextText, dropped := BuildContext(
		results,
		maxContextTokens,
		s.tokenizer,
	)

	if dropped > 0 {
		s.logger.Warn(
			"context truncated to fit token budget",
			zap.Int("chunks_dropped", dropped),
			zap.Int("chunks_included", len(results)-dropped),
			zap.Int("max_context_tokens", maxContextTokens),
		)
	}

	return contextText
}

const (
	historyMessageLimit  = 6 // last 3 turns
	historyTokenBudget   = 1200
	historyPerMessageMax = 300 // tokens
)

var citationMarker = regexp.MustCompile(`\s?\[\d+\]`)

// loadHistory returns recent messages, oldest first, within a token budget.
func (s *Service) loadHistory(ctx context.Context, conversationID uuid.UUID) (string, error) {
	msgs, err := s.chatReader.GetMessages(ctx, conversationID, historyMessageLimit)
	if err != nil {
		return "", err
	}
	// Don't depend on the repository's ordering: sort oldest -> newest.
	slices.SortStableFunc(msgs, func(a, b *models.Message) int { return a.CreatedAt.Compare(b.CreatedAt) })

	var lines []string // collected newest -> oldest so the budget keeps the latest turns
	used := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		text := strings.TrimSpace(citationMarker.ReplaceAllString(m.Content, ""))
		if text == "" {
			continue
		}
		if r := []rune(text); len(r) > historyPerMessageMax*4 {
			text = string(r[:historyPerMessageMax*4]) + "…"
		}
		label := "User"
		if m.Role == consts.MessageRoleAssistant {
			label = "Assistant"
		}
		line := label + ": " + text
		n := s.tokenizer.Count(line)
		if used+n > historyTokenBudget {
			break
		}
		used += n
		lines = append(lines, line)
	}
	slices.Reverse(lines) // back to chronological order
	return strings.Join(lines, "\n"), nil
}

func (s *Service) rewriteQuery(ctx context.Context, query, history string) string {
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	resp, err := s.llm.Generate(rctx, s.prompt.RewriteQueryBuilder(query, history))
	if err != nil {
		s.logger.Warn("query rewrite failed; using original query", zap.Error(err))
		return query
	}
	candidate := strings.Trim(strings.TrimSpace(resp.Text), "\"`")
	if i := strings.IndexByte(candidate, '\n'); i >= 0 {
		candidate = strings.TrimSpace(candidate[:i])
	}
	if candidate == "" || len([]rune(candidate)) > 300 {
		return query
	}
	return candidate
}
