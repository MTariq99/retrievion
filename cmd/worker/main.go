package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/getsentry/sentry-go"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/mtariq99/retrievion/internal/config"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/middleware"
	"github.com/mtariq99/retrievion/internal/storage"
	"github.com/mtariq99/retrievion/pkg/tracing"
)

func main() {
	if err := run(); err != nil {
		log.Printf("worker process failed: %v", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	logger, err := storage.BuildLogger(cfg.App.Env)
	if err != nil {
		return fmt.Errorf("logger: %w", err)
	}
	defer logger.Sync()

	sentryEnabled := cfg.Observability.SentryDSN != ""

	if sentryEnabled {
		if err := middleware.SentryInit(cfg.Observability.SentryDSN, cfg.App.Env); err != nil {
			return fmt.Errorf("sentry initialization: %w", err)
		}

		logger.Info("Sentry initialized for worker")

		defer func() {
			if !sentry.Flush(2 * time.Second) {
				logger.Warn("Sentry events were not flushed before timeout")
			} else {
				logger.Info("Sentry events flushed")
			}
		}()
	} else {
		logger.Info("Sentry disabled: no DSN configured")
	}
	otelEndpoint := cfg.Observability.OTelEndpoint

	var shutdownTracing func(context.Context) error

	if otelEndpoint != "" {
		shutdown, err := tracing.Init(
			context.Background(),
			"retrievion-worker",
			otelEndpoint,
		)
		if err != nil {
			logger.Warn(
				"OpenTelemetry initialization failed; tracing disabled",
				zap.Error(err),
			)
		} else {
			shutdownTracing = shutdown
			logger.Info(
				"OpenTelemetry initialized for worker",
				zap.String("endpoint", otelEndpoint),
			)
		}
	} else {
		logger.Info("OpenTelemetry disabled: no OTEL_ENDPOINT configured")
	}
	if shutdownTracing != nil {
		defer func() {
			traceCtx, cancel := context.WithTimeout(
				context.Background(),
				5*time.Second,
			)
			defer cancel()

			if err := shutdownTracing(traceCtx); err != nil {
				logger.Error(
					"OpenTelemetry shutdown failed",
					zap.Error(err),
				)
			} else {
				logger.Info("OpenTelemetry spans flushed for worker")
			}
		}()
	}
	db, err := storage.InitDB(cfg, logger)
	if err != nil {
		if sentryEnabled {
			sentry.CaptureException(err)
		}
		return fmt.Errorf("db init failed: %w", err)
	}
	defer db.Close()

	workers, cleanup, err := InitializeWorker(db, logger)
	if err != nil {
		if sentryEnabled {
			sentry.CaptureException(err)
		}
		return fmt.Errorf("worker initialization failed: %w", err)
	}
	defer cleanup()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		logger.Info("ingestion worker starting", zap.String("env", cfg.App.Env))
		return workers.Ingestion.Run(gctx)
	})

	g.Go(func() error {
		return workers.Invitations.Run(gctx)
	})

	g.Go(func() error {
		logger.Info("outbox publisher starting")
		return workers.OutboxPublisher.Run(gctx)
	})

	g.Go(func() error {
		logger.Info("ingestion recovery worker starting")
		return workers.Recovery.Run(gctx)
	})

	g.Go(func() error {
		logger.Info("invitation outbox relay starting")
		workers.OutboxRelay.Run(gctx)
		return nil
	})

	g.Go(func() error {
		logger.Info("sources sync worker starting")
		return workers.Sources.Run(gctx)
	})

	errCh := make(chan error, 1)

	go func() {
		errCh <- g.Wait()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			if sentryEnabled {
				sentry.CaptureException(err)
			}
			return fmt.Errorf("worker exited with error: %w", err)
		}

		return nil

	case <-ctx.Done():
		logger.Info("shutdown signal received, draining in-flight jobs...")

		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				if sentryEnabled {
					sentry.CaptureException(err)
				}
				return fmt.Errorf("worker exited with error during shutdown: %w", err)
			}

			logger.Info("worker exited cleanly")
			return nil

		case <-time.After(consts.ShutdownTimeout):
			err := fmt.Errorf(
				"worker shutdown timed out after %s; in-flight jobs may be redelivered",
				consts.ShutdownTimeout,
			)

			logger.Warn(err.Error())

			if sentryEnabled {
				sentry.CaptureException(err)
			}

			return err
		}
	}
}
