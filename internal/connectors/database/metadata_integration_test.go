package database

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mtariq99/retrievion/models"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func openMetadataIntegrationDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration tests")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("opening PostgreSQL test database: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	db.SetMaxOpenConns(2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("connecting to PostgreSQL test database: %v", err)
	}

	return db
}

func runMetadataValidation(t *testing.T, db *sql.DB, config *models.DatabaseTableConfig) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("beginning read-only transaction: %v", err)
	}
	defer tx.Rollback()

	return validateTableConfig(ctx, tx, config)
}

func TestValidateTableConfigIntegration(t *testing.T) {
	db := openMetadataIntegrationDB(t)

	tests := []struct {
		name      string
		config    models.DatabaseTableConfig
		wantErr   bool
		errorText string
	}{
		{
			name: "valid users table",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "users",
				SelectedColumns: []string{"id", "name", "email"},
				PrimaryKey:      []string{"id"},
			},
		},
		{
			name: "valid composite primary key",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "orders",
				SelectedColumns: []string{"tenant_id", "order_id", "amount"},
				PrimaryKey:      []string{"tenant_id", "order_id"},
			},
		},
		{
			name: "missing selected column",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "users",
				SelectedColumns: []string{"id", "name", "missing_column"},
				PrimaryKey:      []string{"id"},
			},
			wantErr:   true,
			errorText: "selected columns not found",
		},
		{
			name: "view is rejected",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "users_view",
				SelectedColumns: []string{"id"},
				PrimaryKey:      []string{"id"},
			},
			wantErr:   true,
			errorText: "does not exist",
		},
		{
			name: "incorrect primary key order",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "orders",
				SelectedColumns: []string{"tenant_id", "order_id", "amount"},
				PrimaryKey:      []string{"order_id", "tenant_id"},
			},
			wantErr:   true,
			errorText: "primary key mismatch",
		},
		{
			name: "primary key not selected",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "users",
				SelectedColumns: []string{"name", "email"},
				PrimaryKey:      []string{"id"},
			},
			wantErr:   true,
			errorText: "must be included in selected_columns",
		},
		{
			name: "duplicate selected column",
			config: models.DatabaseTableConfig{
				Schema:          "connector_test",
				Table:           "users",
				SelectedColumns: []string{"id", "name", "name"},
				PrimaryKey:      []string{"id"},
			},
			wantErr:   true,
			errorText: "duplicate column",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runMetadataValidation(t, db, &tt.config)

			if tt.wantErr && err == nil {
				t.Fatal("expected validation error, got nil")
			}

			if !tt.wantErr && err != nil {
				t.Fatalf("expected validation success, got: %v", err)
			}

			if tt.wantErr && !strings.Contains(err.Error(), tt.errorText) {
				t.Fatalf("expected error containing %q, got %q", tt.errorText, err.Error())
			}
		})
	}
}
