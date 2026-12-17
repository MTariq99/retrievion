package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	LLMRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "llm_requests_total",
			Help: "Total LLM API calls, labeled by model and outcome.",
		},
		[]string{"model", "provider", "status"}, // status: "success" | "error"
	)

	LLMErrorsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "llm_errors_total",
			Help: "LLM call failures, labeled by error category.",
		},
		[]string{"model", "error_type"}, // "timeout" | "rate_limit" | "invalid_request" | ...
	)

	TokensInputTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "llm_tokens_input_total", Help: "Input tokens consumed, by model.",
	}, []string{"model"})

	TokensOutputTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "llm_tokens_output_total", Help: "Output tokens generated, by model.",
	}, []string{"model"})

	CostTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "llm_cost_usd_total", Help: "Estimated LLM cost in USD, by model.",
	}, []string{"model"})

	RetrievalQueriesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "retrieval_queries_total", Help: "Retrieval queries by outcome (hit or empty).",
	}, []string{"outcome"})

	LLMLatencySeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "llm_latency_seconds",
			Help:    "End-to-end LLM call latency. Use histogram, not average — p95/p99 matter more than mean (Section 8).",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 20},
		},
		[]string{"model"},
	)

	TimeToFirstTokenSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "llm_ttft_seconds",
			Help:    "Time to first streamed token — the user-perceived latency signal, distinct from total latency.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5},
		},
		[]string{"model"},
	)

	RetrievalLatencySeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "retrieval_latency_seconds",
			Help:    "Vector/keyword search latency, separate from LLM latency — isolates WHICH stage is slow.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1},
		},
		[]string{"strategy"}, // "vector" | "keyword" | "hybrid"
	)

	EvaluationPassRate = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "evaluation_pass_rate",
			Help: "Latest eval run's pass rate, labeled by dataset — the regression-detection signal for CI/CD gating.",
		},
		[]string{"dataset_name"},
	)

	GroundednessScore = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "groundedness_score",
			Help: "Average faithfulness score of the latest evaluation run.",
		},
		[]string{"dataset_name"},
	)
)
