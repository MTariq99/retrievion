package database

import (
	"context"

	"github.com/mtariq99/retrievion/models"
)

type Credentials struct {
	Username string
	Password string
}

type Record struct {
	SourceURI   string
	Content     string
	ContentHash string
	Metadata    map[string]any
}

type Connector interface {
	TestConnection(ctx context.Context, config models.DatabaseSourceConfig, credentials Credentials) error
	ReadTable(ctx context.Context, config models.DatabaseSourceConfig, credentials Credentials, table models.DatabaseTableConfig, batchSize int, consume func([]Record) error) error
}
