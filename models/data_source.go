package models

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type DataSource struct {
	ID                   uuid.UUID       `json:"id"`
	TenantID             uuid.UUID       `json:"tenant_id"`
	Type                 string          `json:"type"`
	Name                 string          `json:"name"`
	Config               json.RawMessage `json:"config"`
	Status               string          `json:"status"`
	CredentialKeyVersion string          `json:"credential_key_version"`
	SyncIntervalSeconds  *int            `json:"sync_interval_seconds,omitempty"`
	LastSyncedAt         *time.Time      `json:"last_synced_at,omitempty"`
	NextSyncAt           *time.Time      `json:"next_sync_at,omitempty"`
	CreatedBy            uuid.UUID       `json:"created_by"`
	CreatedAt            time.Time       `json:"created_at"`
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

type DatabaseSourceConfig struct {
	Engine   string                `json:"engine"`
	Host     string                `json:"host"`
	Port     int                   `json:"port"`
	Database string                `json:"database"`
	SSLMode  string                `json:"ssl_mode"`
	Tables   []DatabaseTableConfig `json:"tables"`
}

type DatabaseTableConfig struct {
	Schema          string   `json:"schema"`
	Table           string   `json:"table"`
	SelectedColumns []string `json:"selected_columns"`
	PrimaryKey      []string `json:"primary_key"`
}

type DatabaseCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type CreateDatabaseSourceRequest struct {
	Name                string                `json:"name" binding:"required"`
	Host                string                `json:"host" binding:"required"`
	Port                int                   `json:"port" binding:"required"`
	Database            string                `json:"database" binding:"required"`
	SSLMode             string                `json:"ssl_mode"`
	Tables              []DatabaseTableConfig `json:"tables" binding:"required"`
	Credentials         DatabaseCredentials   `json:"credentials" binding:"required"`
	SyncIntervalSeconds *int                  `json:"sync_interval_seconds"`
}
