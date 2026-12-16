//go:build wireinject
// +build wireinject

package main

import (
	"database/sql"

	"github.com/google/wire"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/config"
	"github.com/mtariq99/retrievion/internal/connectors/web"
	"github.com/mtariq99/retrievion/internal/document"

	"github.com/mtariq99/retrievion/internal/embedding"
	"github.com/mtariq99/retrievion/internal/ingestion"
	"github.com/mtariq99/retrievion/internal/notifications"
	"github.com/mtariq99/retrievion/internal/sources"
	"github.com/mtariq99/retrievion/internal/storage"
	"github.com/mtariq99/retrievion/internal/tokenizer"

	"github.com/mtariq99/retrievion/internal/connectors/database"
	"github.com/mtariq99/retrievion/internal/credentials"
	"github.com/mtariq99/retrievion/internal/tenants"
	"github.com/mtariq99/retrievion/pkg/objectstorage"
)

func InitializeWorker(db *sql.DB, logger *zap.Logger) (*Workers, func(), error) {
	wire.Build(
		config.Load,

		// invitation outbox
		tenants.NewTanantRepository,
		tenants.NewOutboxRelay,
		wire.Bind(
			new(tenants.InvitationPublisher),
			new(*storage.RabbitMQQueue),
		),

		notifications.NewEmailService,
		notifications.NewNotificationRepository,
		wire.Bind(
			new(notifications.DeliveryStore),
			new(*notifications.NotificationRepository),
		),
		notifications.NewInvitationWorker,
		wire.Struct(new(Workers), "*"),
		objectstorage.NewB2Storage,
		storage.NewRabbitMQQueue,
		storage.ProvideQueue,
		tokenizer.NewCounter,

		document.NewRepository,
		document.NewOutboxPublisher,

		// embedding
		embedding.NewGeminiProvider,
		wire.Bind(new(embedding.Provider), new(*embedding.GeminiProvider)),
		embedding.NewService,
		wire.Bind(new(ingestion.EmbeddingProvider), new(*embedding.Service)),

		// ingestion
		ingestion.NewRepository,
		ingestion.NewPDFParser,
		ingestion.NewDOCXParser,
		ingestion.NewSnapshotJSONParser,
		ingestion.NewDatabaseJSONParser,
		ingestion.NewParserRegistry,
		wire.Bind(new(ingestion.Parser), new(*ingestion.ParserRegistry)),

		ingestion.NewParentChildChunker,
		wire.Bind(new(ingestion.Chunker), new(*ingestion.ParentChildChunker)),

		ingestion.NewPipeline,
		ingestion.NewWorker,
		ingestion.NewRecoveryWorker,

		// sources (web pages / databases)
		web.NewFetcher,
		wire.Bind(new(sources.PageFetcher), new(*web.Fetcher)),
		sources.NewRepository,
		sources.NewSQLIngester,
		wire.Bind(new(sources.Ingester), new(*sources.SQLIngester)),
		wire.Bind(new(sources.ObjectStore), new(objectstorage.Storage)),
		database.NewPostgresConnector,
		wire.Bind(
			new(database.Connector),
			new(*database.PostgresConnector),
		),

		credentials.NewFromConfig,
		sources.NewWorkerWithDatabase,
	)

	return nil, nil, nil
}
