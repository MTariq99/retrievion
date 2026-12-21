package retrieval

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/pkg/metrics"
	"github.com/mtariq99/retrievion/pkg/tracing"
)

type Retriever interface {
	Retrieve(ctx context.Context, query models.RetrievalQuery) ([]models.RetrievedChunk, error)
}

type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []models.RetrievedChunk) ([]models.RetrievedChunk, error)
}

type KeywordSearcher interface {
	Search(ctx context.Context, tenantID uuid.UUID, userID uuid.UUID, query string, limit int) ([]models.RetrievedChunk, error)
}

type Service struct {
	vectorSearcher  VectorSearcher
	keywordSearcher KeywordSearcher
	fusion          ResultFusion
	reranker        Reranker
	logger          *zap.Logger
}

func NewService(vectorSearcher VectorSearcher, keywordSearcher KeywordSearcher, fusion ResultFusion, reranker Reranker, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}

	return &Service{
		vectorSearcher:  vectorSearcher,
		keywordSearcher: keywordSearcher,
		fusion:          fusion,
		reranker:        reranker,
		logger:          logger,
	}
}

func (s *Service) Retrieve(ctx context.Context, query models.RetrievalQuery) ([]models.RetrievedChunk, error) {
	if query.TenantID == uuid.Nil {
		return nil, fmt.Errorf("tenant ID is required")
	}
	if query.UserID == uuid.Nil {
		return nil, fmt.Errorf("user ID is required")
	}
	if query.Query == "" {
		return nil, fmt.Errorf("query is required")
	}
	if len(query.QueryEmbedding) == 0 {
		return nil, fmt.Errorf("query embedding is required")
	}

	ctx, span := tracing.StartSpan(ctx, "retrieval.retrieve")
	defer span.End()

	start := time.Now()
	defer func() {
		metrics.RetrievalLatencySeconds.WithLabelValues("hybrid").Observe(time.Since(start).Seconds())
	}()

	limit := query.Limit
	if limit <= 0 {
		limit = consts.DefaultRetrievalLimit
	}

	vectorStart := time.Now()
	vectorResults, err := s.vectorSearcher.Search(ctx, query.TenantID, query.UserID, query.QueryEmbedding, limit)
	metrics.RetrievalLatencySeconds.
		WithLabelValues("vector").
		Observe(time.Since(vectorStart).Seconds())

	if err != nil {
		tracing.RecordSpanFailure(span, err, "vector search failed")
		return nil, fmt.Errorf("vector search: %w", err)
	}

	keywordStart := time.Now()
	keywordResults, err := s.keywordSearcher.Search(ctx, query.TenantID, query.UserID, query.Query, limit)
	metrics.RetrievalLatencySeconds.WithLabelValues("keyword").Observe(time.Since(keywordStart).Seconds())

	if err != nil {
		tracing.RecordSpanFailure(span, err, "keyword search failed")
		return nil, fmt.Errorf("keyword search: %w", err)
	}

	fusedResults := s.fusion.Fuse(vectorResults, keywordResults)

	if len(fusedResults) == 0 {
		metrics.RetrievalQueriesTotal.WithLabelValues("empty").Inc()

		tracing.RecordRetrievalSpanAttributes(
			span,
			[]string{},
			[]float64{},
			time.Since(start).Milliseconds(),
		)

		return []models.RetrievedChunk{}, nil
	}

	rerankedResults, err := s.reranker.Rerank(ctx, query.Query, fusedResults)
	if err != nil {
		s.logger.Warn("rerank failed, using original order", zap.Error(err))
		rerankedResults = fusedResults
	}

	if len(rerankedResults) > consts.FinalRetrievalTopN {
		rerankedResults = rerankedResults[:consts.FinalRetrievalTopN]
	}

	chunkIDs := make([]string, 0, len(rerankedResults))
	scores := make([]float64, 0, len(rerankedResults))

	for _, chunk := range rerankedResults {
		chunkIDs = append(chunkIDs, chunk.ChunkID.String())
		scores = append(scores, chunk.Score)
	}

	tracing.RecordRetrievalSpanAttributes(span, chunkIDs, scores, time.Since(start).Milliseconds())

	outcome := "hit"
	if len(rerankedResults) == 0 {
		outcome = "empty"
	}

	metrics.RetrievalQueriesTotal.WithLabelValues(outcome).Inc()

	return rerankedResults, nil
}
