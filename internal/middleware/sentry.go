package middleware

import (
	"github.com/getsentry/sentry-go"
)

func SentryInit(dsn string, env string) error {
	return sentry.Init(sentry.ClientOptions{
		Dsn:              dsn,
		Environment:      env,
		EnableTracing:    true,
		TracesSampleRate: 0.1,
	})
}
