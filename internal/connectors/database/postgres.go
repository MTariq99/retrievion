package database

import (
	"context"
	"crypto/tls"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/mtariq99/retrievion/models"
)

const (
	postgresConnectTimeout  = 10 * time.Second
	postgresMaxOpenConns    = 2
	postgresMaxIdleConns    = 1
	postgresConnMaxLifetime = 5 * time.Minute
	postgresConnMaxIdleTime = time.Minute
)

type PostgresConnector struct{}

func NewPostgresConnector() *PostgresConnector {
	return &PostgresConnector{}
}

func ValidatePostgresConfig(config models.DatabaseSourceConfig) error {
	if config.Engine != "postgres" {
		return fmt.Errorf("database: unsupported engine %q", config.Engine)
	}
	if config.Host == "" || strings.TrimSpace(config.Host) != config.Host {
		return fmt.Errorf("database: invalid hostname")
	}
	if config.Port < 1 || config.Port > 65535 {
		return fmt.Errorf("database: invalid port")
	}
	if config.Host == "" || strings.TrimSpace(config.Host) != config.Host || strings.ContainsAny(config.Host, "/?#@ \t\r\n\x00") {
		return fmt.Errorf("database: invalid hostname")
	}
	if config.Database == "" || strings.ContainsAny(config.Database, "\x00\r\n") {
		return fmt.Errorf("database: invalid database name")
	}
	if config.SSLMode != "" && config.SSLMode != "verify-full" {
		return fmt.Errorf("database: only sslmode=verify-full is supported")
	}

	return nil
}

func buildPostgresURL(config models.DatabaseSourceConfig, credentials Credentials) string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(credentials.Username, credentials.Password),
		Host:   net.JoinHostPort(config.Host, strconv.Itoa(config.Port)),
		Path:   "/" + config.Database,
	}
	query := url.Values{}
	query.Set("sslmode", "verify-full")
	u.RawQuery = query.Encode()
	return u.String()
}

func OpenPostgresDB(ctx context.Context, config models.DatabaseSourceConfig, credentials Credentials) (*sql.DB, error) {
	if err := ValidatePostgresConfig(config); err != nil {
		return nil, err
	}
	if credentials.Username == "" {
		return nil, fmt.Errorf("database: username is required")
	}

	if credentials.Password == "" {
		return nil, fmt.Errorf("database: password is required")
	}
	connStr := buildPostgresURL(config, credentials)
	connConfig, err := pgx.ParseConfig(connStr)
	if err != nil {
		return nil, fmt.Errorf("database: parse PostgreSQL config: %w", err)
	}
	if connConfig.TLSConfig == nil {
		return nil, fmt.Errorf("database: TLS configuration is required")
	}
	// Preserve the original hostname for certificate verification.
	connConfig.TLSConfig = connConfig.TLSConfig.Clone()
	connConfig.TLSConfig.ServerName = config.Host
	connConfig.TLSConfig.MinVersion = tls.VersionTLS12
	connConfig.TLSConfig.InsecureSkipVerify = false

	// TCP connections use validated and pinned IP addresses.
	connConfig.DialFunc = safeDatabaseDialContext
	connConfig.ConnectTimeout = postgresConnectTimeout

	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(postgresMaxOpenConns)
	db.SetMaxIdleConns(postgresMaxIdleConns)
	db.SetConnMaxLifetime(postgresConnMaxLifetime)
	db.SetConnMaxIdleTime(postgresConnMaxIdleTime)

	return db, nil
}

func (p *PostgresConnector) TestConnection(ctx context.Context, config models.DatabaseSourceConfig, credentials Credentials) error {
	db, err := OpenPostgresDB(ctx, config, credentials)
	if err != nil {
		return err
	}
	defer db.Close()
	pingCtx, cancel := context.WithTimeout(ctx, postgresConnectTimeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("database: PostgreSQL connection test failed: %w", err)
	}

	return nil
}
