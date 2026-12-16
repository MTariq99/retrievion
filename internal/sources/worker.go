package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/connectors/database"
	"github.com/mtariq99/retrievion/internal/connectors/web"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/credentials"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/pkg/tracing"
	otelattribute "go.opentelemetry.io/otel/attribute"
)

type PageFetcher interface {
	Fetch(ctx context.Context, rawURL string) (*web.WebPage, error)
}

type Ingester interface {
	Ingest(ctx context.Context, in DocumentInput) (Outcome, error)
	IngestSnapshot(ctx context.Context, in SnapshotInput) (Outcome, error)
}

type workStore interface {
	ClaimRun(ctx context.Context) (*ClaimedRun, error)
	GetSource(ctx context.Context, tenantID, id uuid.UUID) (*models.DataSource, error)
	FinishRun(ctx context.Context, id uuid.UUID, status string, st RunStats, errMsg string) error
	MarkSynced(ctx context.Context, sourceID uuid.UUID, success bool) error
	FailStaleRuns(ctx context.Context, olderThan time.Duration) (int64, error)
	EnqueueDue(ctx context.Context) (int64, error)
	GetCredentials(ctx context.Context, tenantID, sourceID uuid.UUID) ([]byte, string, error)
}

type Worker struct {
	repo              workStore
	fetcher           PageFetcher
	ingester          Ingester
	databaseConnector database.Connector
	encryptor         credentials.Encryptor
	log               *zap.Logger
	Interval          time.Duration
	PageDelay         time.Duration
}

func NewWorker(
	repo *Repository,
	f PageFetcher,
	ing Ingester,
	log *zap.Logger,
) *Worker {
	return newWorker(repo, f, ing, nil, nil, log)
}

func NewWorkerWithDatabase(repo *Repository, f PageFetcher, ing Ingester, dbConnector database.Connector, encryptor credentials.Encryptor, log *zap.Logger) *Worker {
	return newWorker(repo, f, ing, dbConnector, encryptor, log)
}

func newWorker(repo workStore, f PageFetcher, ing Ingester, dbConnector database.Connector, encryptor credentials.Encryptor, log *zap.Logger) *Worker {
	return &Worker{
		repo:              repo,
		fetcher:           f,
		ingester:          ing,
		databaseConnector: dbConnector,
		encryptor:         encryptor,
		log:               log,
		Interval:          5 * time.Second,
		PageDelay:         500 * time.Millisecond,
	}
}

func (w *Worker) Run(ctx context.Context) error {
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		w.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (w *Worker) tick(ctx context.Context) {
	if n, err := w.repo.FailStaleRuns(ctx, 15*time.Minute); err != nil {
		w.log.Error("fail stale sync runs", zap.Error(err))
	} else if n > 0 {
		w.log.Warn("failed stale sync runs", zap.Int64("count", n))
	}
	if _, err := w.repo.EnqueueDue(ctx); err != nil {
		w.log.Error("enqueue due sources", zap.Error(err))
	}
	for ctx.Err() == nil {
		run, err := w.repo.ClaimRun(ctx)
		if err != nil {
			w.log.Error("claim sync run", zap.Error(err))
			return
		}
		if run == nil {
			return
		}
		w.process(ctx, run)
	}
}

func (w *Worker) process(ctx context.Context, run *ClaimedRun) {
	ctx, span := tracing.StartSpan(ctx, "sources.sync", otelattribute.String("sync.run_id", run.ID.String()), otelattribute.String("source.id", run.SourceID.String()))
	defer span.End()

	w.log.Info("sync run started", zap.String("run_id", run.ID.String()), zap.String("source_id", run.SourceID.String()))

	rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	var st RunStats
	var errs []string
	status := consts.SyncCompleted

	defer func() {
		if r := recover(); r != nil {
			status = consts.SyncFailed
			errs = append(errs, fmt.Sprintf("panic: %v", r))
		}
		msg := strings.Join(errs, "; ")
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		bg := context.WithoutCancel(ctx)
		if err := w.repo.FinishRun(bg, run.ID, status, st, msg); err != nil {
			w.log.Error("finish sync run", zap.Error(err))
		}
		if err := w.repo.MarkSynced(bg, run.SourceID, status == consts.SyncCompleted); err != nil {
			w.log.Error("mark source synced", zap.Error(err))
		}
		w.log.Info("sync run finished",
			zap.String("run_id", run.ID.String()),
			zap.String("status", status),
			zap.Int("total", st.Total),
			zap.Int("new", st.New),
			zap.Int("updated", st.Updated),
			zap.Int("unchanged", st.Unchanged),
			zap.Int("failed", st.Failed),
			zap.String("errors", msg))
		span.SetAttributes(otelattribute.String("sync.outcome", status), otelattribute.Int("sync.total", st.Total), otelattribute.Int("sync.failed", st.Failed), otelattribute.Int("sync.new", st.New), otelattribute.Int("sync.updated", st.Updated), otelattribute.Int("sync.unchanged", st.Unchanged))
		if status == consts.SyncFailed {
			tracing.RecordSpanFailure(span, fmt.Errorf("source sync failed: %s", msg), "source synchronization failed")
		}
	}()

	src, err := w.repo.GetSource(rctx, run.TenantID, run.SourceID)
	if err != nil {
		status = consts.SyncFailed
		errs = append(errs, err.Error())
		return
	}

	switch src.Type {
	case consts.SourceTypeWeb:
		var cfg models.WebSourceConfig
		if err := json.Unmarshal(src.Config, &cfg); err != nil {
			status = consts.SyncFailed
			errs = append(errs, "invalid web source config")
			return
		}

		st.Total = len(cfg.URLs)

		for i, u := range cfg.URLs {
			if rctx.Err() != nil {
				status = consts.SyncFailed
				errs = append(errs, "interrupted or timed out")
				return
			}

			if i > 0 {
				select {
				case <-rctx.Done():
					status = consts.SyncFailed
					errs = append(errs, "interrupted or timed out")
					return
				case <-time.After(w.PageDelay):
				}
			}

			out, err := w.syncOne(rctx, run, u)
			if err != nil {
				st.Failed++
				if len(errs) < 5 {
					errs = append(errs, fmt.Sprintf("%s: %v", u, err))
				}
				continue
			}

			updateRunStats(&st, out)
		}

	case consts.SourceTypeDatabase:
		if err := w.syncDatabase(rctx, run, src, &st, &errs); err != nil {
			status = consts.SyncFailed
			errs = append(errs, err.Error())
			return
		}

	default:
		status = consts.SyncFailed
		errs = append(errs, fmt.Sprintf("unsupported source type: %s", src.Type))
		return
	}

	if st.Total > 0 && st.Failed == st.Total {
		status = consts.SyncFailed
	}
}

func (w *Worker) syncOne(ctx context.Context, run *ClaimedRun, rawURL string) (Outcome, error) {
	ctx, span := tracing.StartSpan(ctx, "sources.sync_one", otelattribute.String("source.id", run.SourceID.String()))
	defer span.End()

	fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	fetchCtx, fetchSpan := tracing.StartSpan(fctx, "sources.fetch")

	page, err := w.fetcher.Fetch(fetchCtx, rawURL)
	if err != nil {
		tracing.RecordSpanFailure(fetchSpan, err, "source fetch failed")
		fetchSpan.End()

		tracing.RecordSpanFailure(span, err, "source synchronization failed")

		return 0, fmt.Errorf("fetch: %w", err)
	}
	fetchSpan.End()

	data, err := page.Snapshot.Marshal()
	if err != nil {
		tracing.RecordSpanFailure(span, err, "snapshot serialization failed")
		return 0, fmt.Errorf("marshal snapshot: %w", err)
	}

	// Ingest snapshot.
	ingestCtx, ingestSpan := tracing.StartSpan(fctx, "sources.ingest_snapshot")

	out, err := w.ingester.IngestSnapshot(ingestCtx, SnapshotInput{
		TenantID:    run.TenantID,
		SourceID:    run.SourceID,
		URI:         rawURL,
		Name:        page.Snapshot.Title,
		MIME:        consts.SNAPESHOTMIME,
		Content:     data,
		ContentHash: page.ContentHash,
	})
	if err != nil {
		tracing.RecordSpanFailure(ingestSpan, err, "snapshot ingestion failed")
		ingestSpan.End()

		tracing.RecordSpanFailure(span, err, "source synchronization failed")

		return 0, fmt.Errorf("ingest: %w", err)
	}
	ingestSpan.End()

	span.SetAttributes(otelattribute.String("sync_one.outcome", outcomeName(out)))

	return out, nil
}

func outcomeName(out Outcome) string {
	switch out {
	case Created:
		return "created"
	case Updated:
		return "updated"
	case Unchanged:
		return "unchanged"
	default:
		return "unknown"
	}
}

const databaseReadBatchSize = 100

func updateRunStats(st *RunStats, out Outcome) {
	switch out {
	case Created:
		st.New++
	case Updated:
		st.Updated++
	case Unchanged:
		st.Unchanged++
	default:
		st.Failed++
	}
}

func (w *Worker) syncDatabase(ctx context.Context, run *ClaimedRun, src *models.DataSource, st *RunStats, runErrors *[]string) error {
	if w.databaseConnector == nil {
		return fmt.Errorf("database connector is not configured")
	}
	if w.encryptor == nil {
		return fmt.Errorf("database credentials encryption is not configured")
	}

	var cfg models.DatabaseSourceConfig
	if err := json.Unmarshal(src.Config, &cfg); err != nil {
		return fmt.Errorf("decode database source config: %w", err)
	}
	if len(cfg.Tables) == 0 {
		return fmt.Errorf("database source has no configured tables")
	}

	ciphertext, keyVersion, err := w.repo.GetCredentials(ctx, run.TenantID, run.SourceID)
	if err != nil {
		return fmt.Errorf("load database credentials: %w", err)
	}

	plaintext, err := w.encryptor.Decrypt(ciphertext, keyVersion)
	if err != nil {
		return fmt.Errorf("decrypt database credentials: %w", err)
	}

	var storedCredentials models.DatabaseCredentials
	decodeErr := json.Unmarshal(plaintext, &storedCredentials)
	clearBytes(plaintext)

	if decodeErr != nil {
		return fmt.Errorf("decode database credentials: %w", decodeErr)
	}

	if strings.TrimSpace(storedCredentials.Username) == "" ||
		storedCredentials.Password == "" {
		return fmt.Errorf("database credentials are incomplete")
	}

	dbCredentials := database.Credentials{
		Username: storedCredentials.Username,
		Password: storedCredentials.Password,
	}

	// Do not retain the credential strings after this sync.
	defer func() {
		storedCredentials.Username = ""
		storedCredentials.Password = ""
		dbCredentials.Username = ""
		dbCredentials.Password = ""
	}()

	for _, table := range cfg.Tables {
		if err := ctx.Err(); err != nil {
			return err
		}

		rowsBefore := st.Total

		readErr := w.databaseConnector.ReadTable(
			ctx,
			cfg,
			dbCredentials,
			table,
			databaseReadBatchSize,
			func(records []database.Record) error {
				for _, record := range records {
					st.Total++

					outcome, ingestErr := w.ingester.Ingest(ctx, DocumentInput{
						TenantID:    run.TenantID,
						SourceID:    run.SourceID,
						URI:         record.SourceURI,
						Name:        table.Schema + "." + table.Table,
						MIME:        consts.DATABASERECORDMIME,
						Content:     []byte(record.Content),
						ContentHash: record.ContentHash,
					})

					if ingestErr != nil {
						st.Failed++
						*runErrors = append(
							*runErrors,
							fmt.Sprintf(
								"ingest database record %s: %v",
								record.SourceURI,
								ingestErr,
							),
						)
						continue
					}

					updateRunStats(st, outcome)
				}

				return nil
			},
		)

		if readErr != nil {
			// A failed table read is a failed sync unit. If it yielded no
			// records, count the table itself so the run isn't reported
			// as successfully syncing zero records.
			if st.Total == rowsBefore {
				st.Total++
			}
			st.Failed++

			*runErrors = append(
				*runErrors,
				fmt.Sprintf(
					"read database table %s.%s: %v",
					table.Schema,
					table.Table,
					readErr,
				),
			)
		}
	}

	return nil
}

func clearBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}
