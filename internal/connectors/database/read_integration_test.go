package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mtariq99/retrievion/models"
)

func createReadTestTable(t *testing.T, db *sql.DB, tableName string, definition string) string {
	t.Helper()

	name := fmt.Sprintf("%s_%d", tableName, time.Now().UnixNano())
	qualifiedName := quoteIdentifier("connector_test") + "." + quoteIdentifier(name)

	query := "CREATE TABLE " + qualifiedName + " (" + definition + ")"

	if _, err := db.Exec(query); err != nil {
		t.Fatalf("creating test table: %v", err)
	}

	t.Cleanup(func() {
		_, err := db.Exec("DROP TABLE IF EXISTS " + qualifiedName)
		if err != nil {
			t.Errorf("dropping test table: %v", err)
		}
	})

	return name
}

func decodeRecordRow(t *testing.T, content string) map[string]any {
	t.Helper()

	var envelope struct {
		Table string         `json:"table"`
		Row   map[string]any `json:"row"`
	}

	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.UseNumber()

	if err := decoder.Decode(&envelope); err != nil {
		t.Fatalf("decoding record content: %v", err)
	}

	if envelope.Table == "" {
		t.Fatal("record table is empty")
	}

	return envelope.Row
}

func TestReadTableSinglePrimaryKeyIntegration(t *testing.T) {
	db := openMetadataIntegrationDB(t)

	tableName := createReadTestTable(
		t,
		db,
		"read_users",
		"id BIGINT PRIMARY KEY, name TEXT NOT NULL",
	)

	for i := int64(1); i <= 5; i++ {
		_, err := db.Exec(
			"INSERT INTO "+quoteIdentifier("connector_test")+"."+quoteIdentifier(tableName)+
				" (id, name) VALUES ($1, $2)",
			i,
			fmt.Sprintf("user-%d", i),
		)
		if err != nil {
			t.Fatalf("inserting test row: %v", err)
		}
	}

	config := models.DatabaseSourceConfig{
		Database: "retrievion",
	}

	table := models.DatabaseTableConfig{
		Schema:          "connector_test",
		Table:           tableName,
		SelectedColumns: []string{"id", "name"},
		PrimaryKey:      []string{"id"},
	}

	var actualIDs []int64

	err := readTable(
		context.Background(),
		db,
		config,
		table,
		2,
		func(records []Record) error {
			if len(records) > 2 {
				t.Fatalf("batch contains %d records; expected at most 2", len(records))
			}

			for _, record := range records {
				row := decodeRecordRow(t, record.Content)

				id, err := row["id"].(json.Number).Int64()
				if err != nil {
					t.Fatalf("decoding record ID: %v", err)
				}

				actualIDs = append(actualIDs, id)

				if record.SourceURI == "" {
					t.Fatal("record source URI is empty")
				}
				if record.ContentHash == "" {
					t.Fatal("record content hash is empty")
				}
			}

			return nil
		},
	)
	if err != nil {
		t.Fatalf("reading table: %v", err)
	}

	expectedIDs := []int64{1, 2, 3, 4, 5}

	if !reflect.DeepEqual(actualIDs, expectedIDs) {
		t.Fatalf("unexpected IDs: got %v, want %v", actualIDs, expectedIDs)
	}
}

func TestReadTableCompositePrimaryKeyIntegration(t *testing.T) {
	db := openMetadataIntegrationDB(t)

	tableName := createReadTestTable(
		t,
		db,
		"read_orders",
		"tenant_id BIGINT NOT NULL, order_id BIGINT NOT NULL, amount NUMERIC(12,2), PRIMARY KEY (tenant_id, order_id)",
	)

	insertQuery := "INSERT INTO " +
		quoteIdentifier("connector_test") + "." + quoteIdentifier(tableName) +
		" (tenant_id, order_id, amount) VALUES ($1, $2, $3)"

	testRows := []struct {
		tenantID int64
		orderID  int64
		amount   string
	}{
		{1, 1, "100.50"},
		{1, 3, "200.75"},
		{2, 1, "300.25"},
		{2, 2, "400.00"},
		{3, 1, "500.99"},
	}

	for _, row := range testRows {
		if _, err := db.Exec(insertQuery, row.tenantID, row.orderID, row.amount); err != nil {
			t.Fatalf("inserting test order: %v", err)
		}
	}

	config := models.DatabaseSourceConfig{
		Database: "retrievion",
	}

	table := models.DatabaseTableConfig{
		Schema:          "connector_test",
		Table:           tableName,
		SelectedColumns: []string{"tenant_id", "order_id", "amount"},
		PrimaryKey:      []string{"tenant_id", "order_id"},
	}

	type key struct {
		tenantID int64
		orderID  int64
	}

	var actualKeys []key

	err := readTable(
		context.Background(),
		db,
		config,
		table,
		2,
		func(records []Record) error {
			for _, record := range records {
				row := decodeRecordRow(t, record.Content)

				tenantID, err := row["tenant_id"].(json.Number).Int64()
				if err != nil {
					return fmt.Errorf("decode tenant ID: %w", err)
				}

				orderID, err := row["order_id"].(json.Number).Int64()
				if err != nil {
					return fmt.Errorf("decode order ID: %w", err)
				}

				actualKeys = append(actualKeys, key{
					tenantID: tenantID,
					orderID:  orderID,
				})
			}

			return nil
		},
	)
	if err != nil {
		t.Fatalf("reading composite-key table: %v", err)
	}

	expectedKeys := []key{
		{1, 1},
		{1, 3},
		{2, 1},
		{2, 2},
		{3, 1},
	}

	if !reflect.DeepEqual(actualKeys, expectedKeys) {
		t.Fatalf("unexpected composite keys: got %v, want %v", actualKeys, expectedKeys)
	}
}

func TestReadTableConsumerErrorIntegration(t *testing.T) {
	db := openMetadataIntegrationDB(t)

	tableName := createReadTestTable(
		t,
		db,
		"read_consumer_error",
		"id BIGINT PRIMARY KEY",
	)

	for i := int64(1); i <= 3; i++ {
		_, err := db.Exec(
			"INSERT INTO "+quoteIdentifier("connector_test")+"."+quoteIdentifier(tableName)+
				" (id) VALUES ($1)",
			i,
		)
		if err != nil {
			t.Fatalf("inserting test row: %v", err)
		}
	}

	table := models.DatabaseTableConfig{
		Schema:          "connector_test",
		Table:           tableName,
		SelectedColumns: []string{"id"},
		PrimaryKey:      []string{"id"},
	}

	expectedErr := errors.New("consumer failed")
	calls := 0

	err := readTable(
		context.Background(),
		db,
		models.DatabaseSourceConfig{Database: "retrievion"},
		table,
		2,
		func(records []Record) error {
			calls++
			return expectedErr
		},
	)

	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected consumer error %v, got %v", expectedErr, err)
	}

	if calls != 1 {
		t.Fatalf("consumer called %d times; expected exactly once", calls)
	}
}

func TestReadTableInvalidBatchSizeIntegration(t *testing.T) {
	db := openMetadataIntegrationDB(t)

	table := models.DatabaseTableConfig{
		Schema:          "connector_test",
		Table:           "users",
		SelectedColumns: []string{"id"},
		PrimaryKey:      []string{"id"},
	}

	for _, batchSize := range []int{0, -1, maxReadBatchSize + 1} {
		t.Run(fmt.Sprintf("batch_size_%d", batchSize), func(t *testing.T) {
			err := readTable(
				context.Background(),
				db,
				models.DatabaseSourceConfig{Database: "retrievion"},
				table,
				batchSize,
				func([]Record) error {
					return nil
				},
			)

			if err == nil {
				t.Fatalf("expected error for batch size %d", batchSize)
			}
		})
	}
}
