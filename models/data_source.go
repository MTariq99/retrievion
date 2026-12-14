package models

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	SourceTypeWeb      = "web"
	SourceTypeDatabase = "database"

	SyncQueued    = "queued"
	SyncRunning   = "running"
	SyncCompleted = "completed"
	SyncFailed    = "failed"
)

type DataSource struct {
	ID                  uuid.UUID       `json:"id"`
	TenantID            uuid.UUID       `json:"tenant_id"`
	Type                string          `json:"type"`
	Name                string          `json:"name"`
	Config              json.RawMessage `json:"config"`
	Status              string          `json:"status"`
	SyncIntervalSeconds *int            `json:"sync_interval_seconds,omitempty"`
	LastSyncedAt        *time.Time      `json:"last_synced_at,omitempty"`
	NextSyncAt          *time.Time      `json:"next_sync_at,omitempty"`
	CreatedBy           uuid.UUID       `json:"created_by"`
	CreatedAt           time.Time       `json:"created_at"`
}

// WebSourceConfig is stored in data_sources.config for type "web".
type WebSourceConfig struct {
	URLs []string `json:"urls"`
}

type CreateWebSourceRequest struct {
	Name                string   `json:"name" binding:"required"`
	URLs                []string `json:"urls" binding:"required"`
	SyncIntervalSeconds *int     `json:"sync_interval_seconds"` // nil = manual only, otherwise >= 300
}

type SyncRun struct {
	ID             uuid.UUID  `json:"id"`
	SourceID       uuid.UUID  `json:"source_id"`
	Status         string     `json:"status"`
	ItemsTotal     int        `json:"items_total"`
	ItemsNew       int        `json:"items_new"`
	ItemsUpdated   int        `json:"items_updated"`
	ItemsUnchanged int        `json:"items_unchanged"`
	ItemsFailed    int        `json:"items_failed"`
	Error          *string    `json:"error,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
}

type LatestDocumentVersion struct {
	Version     int
	ContentHash string
	Status      string
	JobStatus   string
}
