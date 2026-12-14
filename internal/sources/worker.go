package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/connectors/web"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/models"
)

type PageFetcher interface {
	Fetch(ctx context.Context, rawURL string) (*web.WebPage, error)
}

type Ingester interface {
	IngestSnapshot(ctx context.Context, in SnapshotInput) (Outcome, error)
}

type workStore interface {
	ClaimRun(ctx context.Context) (*ClaimedRun, error)
	GetSource(ctx context.Context, tenantID, id uuid.UUID) (*models.DataSource, error)
	FinishRun(ctx context.Context, id uuid.UUID, status string, st RunStats, errMsg string) error
	MarkSynced(ctx context.Context, sourceID uuid.UUID, success bool) error
	FailStaleRuns(ctx context.Context, olderThan time.Duration) (int64, error)
	EnqueueDue(ctx context.Context) (int64, error)
}

type Worker struct {
	repo      workStore
	fetcher   PageFetcher
	ingester  Ingester
	log       *zap.Logger
	Interval  time.Duration
	PageDelay time.Duration
}

func NewWorker(repo *Repository, f PageFetcher, ing Ingester, log *zap.Logger) *Worker {
	return &Worker{
		repo:      repo,
		fetcher:   f,
		ingester:  ing,
		log:       log,
		Interval:  5 * time.Second,
		PageDelay: 500 * time.Millisecond,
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
	w.log.Info("sync run started", zap.String("run_id", run.ID.String()), zap.String("source_id", run.SourceID.String()))

	rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	var st RunStats
	var errs []string
	status := models.SyncCompleted

	defer func() {
		if r := recover(); r != nil {
			status = models.SyncFailed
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
		// Always reschedule, success or not. last_synced_at only moves on success.
		if err := w.repo.MarkSynced(bg, run.SourceID, status == models.SyncCompleted); err != nil {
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
	}()

	src, err := w.repo.GetSource(rctx, run.TenantID, run.SourceID)
	if err != nil {
		status = models.SyncFailed
		errs = append(errs, err.Error())
		return
	}
	var cfg models.WebSourceConfig
	if err := json.Unmarshal(src.Config, &cfg); err != nil || src.Type != models.SourceTypeWeb {
		status = models.SyncFailed
		errs = append(errs, "invalid source config")
		return
	}

	st.Total = len(cfg.URLs)
	for i, u := range cfg.URLs {
		if rctx.Err() != nil {
			status = models.SyncFailed
			errs = append(errs, "interrupted or timed out")
			return
		}
		if i > 0 {
			select { // polite delay, but stop waiting on shutdown
			case <-rctx.Done():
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
		switch out {
		case Created:
			st.New++
		case Updated:
			st.Updated++
		case Unchanged:
			st.Unchanged++
		}
	}
	if st.Failed == st.Total && st.Total > 0 {
		status = models.SyncFailed
	}
}

func (w *Worker) syncOne(ctx context.Context, run *ClaimedRun, rawURL string) (Outcome, error) {
	fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	page, err := w.fetcher.Fetch(fctx, rawURL)
	if err != nil {
		return 0, fmt.Errorf("fetch: %w", err)
	}
	data, err := page.Snapshot.Marshal()
	if err != nil {
		return 0, fmt.Errorf("marshal snapshot: %w", err)
	}
	out, err := w.ingester.IngestSnapshot(fctx, SnapshotInput{
		TenantID: run.TenantID, SourceID: run.SourceID, URI: rawURL,
		Name: page.Snapshot.Title, MIME: consts.SnapshotMIME,
		Content: data, ContentHash: page.ContentHash,
	})
	if err != nil {
		return 0, fmt.Errorf("ingest: %w", err)
	}
	return out, nil
}
