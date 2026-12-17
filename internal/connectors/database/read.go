package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mtariq99/retrievion/models"
)

const (
	minReadBatchSize = 1
	maxReadBatchSize = 1000
)

func (p *PostgresConnector) ReadTable(ctx context.Context, config models.DatabaseSourceConfig, credentials Credentials, table models.DatabaseTableConfig, batchSize int, consume func([]Record) error) error {
	if consume == nil {
		return fmt.Errorf("database: record consumer is required")
	}
	if batchSize < minReadBatchSize || batchSize > maxReadBatchSize {
		return fmt.Errorf("database: batch size must be between %d and %d", minReadBatchSize, maxReadBatchSize)
	}
	db, err := OpenPostgresDB(ctx, config, credentials)
	if err != nil {
		return fmt.Errorf("database: open PostgreSQL connection: %w", err)
	}
	defer db.Close()
	if err := readTable(ctx, db, config, table, batchSize, consume); err != nil {
		return fmt.Errorf("database: read table %s.%s: %w", table.Schema, table.Table, err)
	}

	return nil
}

// readTable is separated from the connection setup so integration tests can
// exercise the reader against a local PostgreSQL database.
func readTable(ctx context.Context, db *sql.DB, config models.DatabaseSourceConfig, table models.DatabaseTableConfig, batchSize int, consume func([]Record) error) error {
	if db == nil {
		return fmt.Errorf("database: database connection is required")
	}
	if consume == nil {
		return fmt.Errorf("database: record consumer is required")
	}
	if batchSize < minReadBatchSize || batchSize > maxReadBatchSize {
		return fmt.Errorf("database: invalid batch size %d", batchSize)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return fmt.Errorf("database: begin read transaction: %w", err)
	}
	defer tx.Rollback()
	if err := validateTableConfig(ctx, tx, &table); err != nil {
		return fmt.Errorf("database: validate table configuration: %w", err)
	}
	columns := make([]string, len(table.SelectedColumns))
	for i, column := range table.SelectedColumns {
		columns[i] = quoteIdentifier(column)
	}
	orderColumns := make([]string, len(table.PrimaryKey))
	for i, column := range table.PrimaryKey {
		orderColumns[i] = quoteIdentifier(column)
	}
	selectColumns := strings.Join(columns, ", ")
	orderBy := strings.Join(orderColumns, ", ")
	qualifiedTable := quoteIdentifier(table.Schema) + "." + quoteIdentifier(table.Table)
	var cursor []any

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		query, args := buildBatchQuery(selectColumns, qualifiedTable, orderBy, table.PrimaryKey, cursor, batchSize)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		records, nextCursor, err := scanBatch(rows, config, table)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			break
		}
		if err := consume(records); err != nil {
			return fmt.Errorf("database: consume record batch: %w", err)
		}
		cursor = nextCursor

		if len(records) < batchSize {
			break
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("database: commit read transaction: %w", err)
	}

	return nil
}

func buildBatchQuery(selectColumns string, qualifiedTable string, orderBy string, primaryKeys []string, cursor []any, batchSize int) (string, []any) {
	query := "SELECT " + selectColumns + " FROM " + qualifiedTable
	args := make([]any, 0, len(cursor)+1)
	if len(cursor) > 0 {
		quotedKeys := make([]string, len(primaryKeys))
		for i, pk := range primaryKeys {
			quotedKeys[i] = quoteIdentifier(pk)
		}
		placeholders := make([]string, len(cursor))
		for i, value := range cursor {
			placeholders[i] = "$" + strconv.Itoa(i+1)
			args = append(args, value)
		}
		query += " WHERE (" + strings.Join(quotedKeys, ", ") + ") > (" + strings.Join(placeholders, ", ") + ")"
	}
	query += " ORDER BY " + orderBy
	query += " LIMIT $" + strconv.Itoa(len(args)+1)
	args = append(args, batchSize)

	return query, args
}

func scanBatch(rows *sql.Rows, config models.DatabaseSourceConfig, table models.DatabaseTableConfig) ([]Record, []any, error) {
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, fmt.Errorf("database: get result columns: %w", err)
	}

	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, fmt.Errorf("database: get column types: %w", err)
	}

	records := make([]Record, 0)
	var nextCursor []any

	for rows.Next() {
		rawValues := make([]any, len(columns))
		destinations := make([]any, len(columns))

		for i := range rawValues {
			destinations[i] = &rawValues[i]
		}

		if err := rows.Scan(destinations...); err != nil {
			return nil, nil, fmt.Errorf("database: scan row: %w", err)
		}

		columnIndexes := make(map[string]int, len(columns))

		row := make(map[string]any, len(columns))
		for i, column := range columns {
			columnIndexes[column] = i

			value, err := normalizeDatabaseValue(
				rawValues[i],
				columnTypes[i].DatabaseTypeName(),
			)
			if err != nil {
				return nil, nil, fmt.Errorf(
					"database: normalize column %q: %w",
					column,
					err,
				)
			}

			row[column] = value
		}

		content, err := json.Marshal(map[string]any{
			"table": table.Table,
			"row":   row,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("database: encode row: %w", err)
		}

		hash := sha256.Sum256(content)

		sourceURI, err := buildRecordURI(config, table, row)
		if err != nil {
			return nil, nil, fmt.Errorf("database: build record URI: %w", err)
		}

		records = append(records, Record{
			SourceURI:   sourceURI,
			Content:     string(content),
			ContentHash: hex.EncodeToString(hash[:]),
			Metadata: map[string]any{
				"engine":   "postgres",
				"database": config.Database,
				"schema":   table.Schema,
				"table":    table.Table,
			},
		})

		// Keep the original driver values for the next keyset query.
		nextCursor = make([]any, len(table.PrimaryKey))
		for i, key := range table.PrimaryKey {
			columnIndex, exists := columnIndexes[key]
			if !exists {
				return nil, nil, fmt.Errorf(
					"database: primary key column %q missing from scanned row",
					key,
				)
			}

			value := rawValues[columnIndex]
			if bytes, ok := value.([]byte); ok {
				value = append([]byte(nil), bytes...)
			}

			nextCursor[i] = value
		}
	}

	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("database: iterate rows: %w", err)
	}

	return records, nextCursor, nil
}

func normalizeDatabaseValue(value any, databaseType string) (any, error) {
	if value == nil {
		return nil, nil
	}

	switch v := value.(type) {
	case []byte:
		return normalizeDatabaseBytes(v, databaseType)
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano), nil
	case int64, float64, bool:
		return v, nil
	case string:
		return normalizeDatabaseString(v, databaseType)
	default:
		return nil, fmt.Errorf("unsupported PostgreSQL value type %T", value)
	}
}

func normalizeDatabaseString(value, databaseType string) (any, error) {
	switch strings.ToUpper(databaseType) {
	case "NUMERIC", "DECIMAL":
		if json.Valid([]byte(value)) {
			return json.Number(value), nil
		}
		return value, nil

	case "JSON", "JSONB":
		var decoded any
		decoder := json.NewDecoder(strings.NewReader(value))
		decoder.UseNumber()

		if err := decoder.Decode(&decoded); err != nil {
			return nil, fmt.Errorf("parse JSON value: %w", err)
		}

		return decoded, nil

	default:
		return value, nil
	}
}

func normalizeDatabaseBytes(value []byte, databaseType string) (any, error) {
	text := string(value)

	switch strings.ToUpper(databaseType) {
	case "BYTEA":
		return base64.StdEncoding.EncodeToString(value), nil

	case "SMALLINT", "INTEGER", "BIGINT", "INT2", "INT4", "INT8":
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse integer: %w", err)
		}
		return n, nil

	case "NUMERIC", "DECIMAL":
		if _, err := strconv.ParseFloat(text, 64); err != nil {
			return text, nil
		}
		return json.Number(text), nil

	case "REAL", "FLOAT4", "DOUBLE PRECISION", "FLOAT8":
		n, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, fmt.Errorf("parse floating-point value: %w", err)
		}
		return n, nil

	case "JSON", "JSONB":
		var decoded any
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded); err != nil {
			return nil, fmt.Errorf("parse JSON value: %w", err)
		}
		return decoded, nil

	default:
		return text, nil
	}
}

func buildRecordURI(config models.DatabaseSourceConfig, table models.DatabaseTableConfig, row map[string]any) (string, error) {
	keyValues := make([]any, len(table.PrimaryKey))
	for i, key := range table.PrimaryKey {
		value, exists := row[key]
		if !exists {
			return "", fmt.Errorf("primary key column %q is missing", key)
		}
		keyValues[i] = value
	}

	encodedKeys, err := json.Marshal(keyValues)
	if err != nil {
		return "", fmt.Errorf("encode primary key: %w", err)
	}

	keyToken := base64.RawURLEncoding.EncodeToString(encodedKeys)

	// This URI deliberately excludes credentials and connection details.
	return "postgres-row:///" +
		url.PathEscape(config.Database) + "/" +
		url.PathEscape(table.Schema) + "/" +
		url.PathEscape(table.Table) + "/" +
		keyToken, nil
}

func quoteIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}
