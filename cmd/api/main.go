package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/getsentry/sentry-go"
	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/mtariq99/retrievion/internal/config"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/middleware"
	"github.com/mtariq99/retrievion/internal/storage"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/pkg/tracing"
	"go.uber.org/zap"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	logger, err := storage.BuildLogger(cfg.App.Env)
	if err != nil {
		log.Fatalf("logger: %v", err)
	}
	defer logger.Sync()
	sentryEnabled := cfg.Observability.SentryDSN != ""

	if sentryEnabled {
		if err := middleware.SentryInit(
			cfg.Observability.SentryDSN,
			cfg.App.Env,
		); err != nil {
			logger.Fatal("sentry initialization failed", zap.Error(err))
		}

		logger.Info("Sentry initialized")
	} else {
		logger.Info("Sentry disabled: no DSN configured")
	}
	var shutdownTracing func(context.Context) error

	if endpoint := strings.TrimSpace(cfg.Observability.OTelEndpoint); endpoint != "" {
		shutdown, err := tracing.Init(
			context.Background(),
			"retrievion-api",
			strings.TrimPrefix(strings.TrimPrefix(endpoint, "http://"), "https://"),
		)
		if err != nil {
			logger.Warn(
				"OpenTelemetry initialization failed; tracing disabled",
				zap.Error(err),
			)
		} else {
			shutdownTracing = shutdown
			logger.Info(
				"OpenTelemetry initialized",
				zap.String("endpoint", endpoint),
			)
		}
	} else {
		logger.Info("OpenTelemetry disabled: no OTEL_ENDPOINT configured")
	}

	db, err := storage.InitDB(cfg, logger)
	if err != nil {
		logger.Fatal("db init failed", zap.Error(err))
	}
	defer db.Close()
	migrationDSN := cfg.Database.DSN
	if migrationDSN == "" {
		migrationDSN = cfg.Database.URL
	}

	if err = storage.RunMigrations(migrationDSN, cfg.Database.MigrationPath, logger); err != nil {
		logger.Fatal("failed to run migrations", zap.Error(err))
	}

	handler, cleanup, err := InitializeAPI(db, logger)
	if err != nil {
		logger.Fatal("wire init failed", zap.Error(err))
	}
	defer cleanup()

	r := gin.New()
	if err := r.SetTrustedProxies(nil); err != nil {
		logger.Fatal("failed to configure trusted proxies", zap.Error(err))
	}
	r.Use(gin.Recovery())
	r.Use(middleware.Logging(logger))
	if sentryEnabled {
		r.Use(sentrygin.New(sentrygin.Options{
			Repanic:         true,
			WaitForDelivery: false,
			Timeout:         2 * time.Second,
		}))
	}
	r.Use(buildCORS(cfg))

	handler.RegisterRoutes(r)
	addr := fmt.Sprintf(":%s", cfg.Server.Port)
	srv := &http.Server{
		Addr:         addr,
		Handler:      middleware.RequestTracing(r),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		logger.Info("API server starting", zap.String("addr", addr), zap.String("env", cfg.App.Env))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatal("server listen error", zap.Error(err))
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutdown signal received, draining connections...")

	ctx, cancel := context.WithTimeout(context.Background(), consts.ShutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("forced shutdown after timeout", zap.Error(err))
	} else {
		logger.Info("server exited cleanly")
	}
	if sentryEnabled {
		if !sentry.Flush(2 * time.Second) {
			logger.Warn("Sentry events were not flushed before timeout")
		} else {
			logger.Info("Sentry events flushed")
		}
	}
	if shutdownTracing != nil {
		traceCtx, traceCancel := context.WithTimeout(
			context.Background(),
			5*time.Second,
		)

		if err := shutdownTracing(traceCtx); err != nil {
			logger.Error("OpenTelemetry shutdown failed", zap.Error(err))
		} else {
			logger.Info("OpenTelemetry spans flushed")
		}

		traceCancel()
	}
}

func buildCORS(cfg *models.Config) gin.HandlerFunc {
	origins := strings.Split(cfg.Server.AllowedOrigins, ",")
	for i, o := range origins {
		origins[i] = strings.TrimSpace(o)
	}

	return cors.New(cors.Config{
		AllowOrigins:     origins,
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Authorization", "X-CSRF-Token"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	})
}
