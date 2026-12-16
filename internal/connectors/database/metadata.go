package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lib/pq"
	"github.com/mtariq99/retrievion/models"
)

func validateTableConfig(ctx context.Context, tx *sql.Tx, table *models.DatabaseTableConfig) error {
	if table == nil {
		return errors.New("table configuration cannot be nil")
	}

	if err := validateIdentifier(table.Schema, "schema"); err != nil {
		return err
	}
	if err := validateIdentifier(table.Table, "table"); err != nil {
		return err
	}
	if len(table.SelectedColumns) == 0 {
		return fmt.Errorf("table %s.%s: selected_columns cannot be empty", table.Schema, table.Table)
	}
	exists, err := checkTableExists(ctx, tx, table.Schema, table.Table)
	if err != nil {
		return fmt.Errorf("checking table %s.%s: %w", table.Schema, table.Table, err)
	}
	if !exists {
		return fmt.Errorf("table %s.%s does not exist", table.Schema, table.Table)
	}

	seenCols := make(map[string]struct{}, len(table.SelectedColumns))
	for i, col := range table.SelectedColumns {
		if err := validateIdentifier(col, fmt.Sprintf("selected_columns[%d]", i)); err != nil {
			return fmt.Errorf("table %s.%s: %w", table.Schema, table.Table, err)
		}
		if _, dup := seenCols[col]; dup {
			return fmt.Errorf("table %s.%s: duplicate column %q in selected_columns", table.Schema, table.Table, col)
		}
		seenCols[col] = struct{}{}
	}
	missingCols, err := findMissingColumns(ctx, tx, table.Schema, table.Table, table.SelectedColumns)
	if err != nil {
		return fmt.Errorf("checking selected columns for %s.%s: %w", table.Schema, table.Table, err)
	}
	if len(missingCols) > 0 {
		return fmt.Errorf("selected columns not found in %s.%s: %s",
			table.Schema, table.Table, strings.Join(missingCols, ", "))
	}
	if len(table.PrimaryKey) == 0 {
		return fmt.Errorf("table %s.%s: primary keys cannot be empty", table.Schema, table.Table)
	}
	seenPk := make(map[string]struct{}, len(table.PrimaryKey))
	for i, pk := range table.PrimaryKey {
		if err := validateIdentifier(pk, fmt.Sprintf("primary_keys[%d]", i)); err != nil {
			return fmt.Errorf("table %s.%s: %w", table.Schema, table.Table, err)
		}
		if _, dupPK := seenPk[pk]; dupPK {
			return fmt.Errorf("table %s.%s: duplicate primary %q in primary keys", table.Schema, table.Table, pk)
		}
		seenPk[pk] = struct{}{}
	}
	// Ensure every primary-key column is included in selected columns.
	selected := make(map[string]struct{}, len(table.SelectedColumns))

	for _, col := range table.SelectedColumns {
		selected[col] = struct{}{}
	}

	for _, pk := range table.PrimaryKey {
		if _, ok := selected[pk]; !ok {
			return fmt.Errorf(
				"table %s.%s: primary key column %q must be included in selected_columns",
				table.Schema,
				table.Table,
				pk,
			)
		}
	}
	if err := validatePrimaryKeyMatches(ctx, tx, table); err != nil {
		return err
	}

	return nil
}

func validateNames(schema, table string) error {
	if err := validateIdentifier(schema, "schema"); err != nil {
		return err
	}

	if err := validateIdentifier(table, "table"); err != nil {
		return err
	}

	return nil
}

func checkTableExists(ctx context.Context, db *sql.Tx, schema, table string) (bool, error) {
	if err := validateNames(schema, table); err != nil {
		return false, err
	}
	const q = `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n
			ON n.oid = c.relnamespace
			WHERE n.nspname = $1
			AND c.relname = $2
			AND c.relkind = 'r'
		)
	`
	var exists bool
	err := db.QueryRowContext(ctx, q, schema, table).Scan(&exists)
	return exists, err
}

func findMissingColumns(ctx context.Context, tx *sql.Tx, schema, table string, cols []string) ([]string, error) {
	const query = `
        SELECT c.col
        FROM unnest($3::text[]) AS c(col)
        WHERE NOT EXISTS (
            SELECT 1
            FROM information_schema.columns
            WHERE table_schema = $1
              AND table_name   = $2
              AND column_name  = c.col
        )`

	rows, err := tx.QueryContext(ctx, query, schema, table, pq.Array(cols))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var missing []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, err
		}
		missing = append(missing, col)
	}
	return missing, rows.Err()
}

func getActualPrimaryKey(ctx context.Context, tx *sql.Tx, schema, table string) ([]string, error) {
	const query = `
			SELECT a.attname
			FROM pg_index i
			CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
			JOIN pg_attribute a
			ON a.attrelid = i.indrelid
			AND a.attnum = k.attnum
			WHERE i.indrelid = to_regclass(format('%I.%I', $1::text, $2::text))
			AND i.indisprimary
			AND k.ord <= i.indnkeyatts
			ORDER BY k.ord
`

	rows, err := tx.QueryContext(ctx, query, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pk []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, err
		}
		pk = append(pk, col)
	}
	return pk, rows.Err()
}

func validatePrimaryKeyMatches(ctx context.Context, tx *sql.Tx, table *models.DatabaseTableConfig) error {
	actual, err := getActualPrimaryKey(ctx, tx, table.Schema, table.Table)
	if err != nil {
		return fmt.Errorf("reading primary key of %s.%s: %w", table.Schema, table.Table, err)
	}

	if len(actual) == 0 {
		return fmt.Errorf("table %s.%s has no primary key in the database", table.Schema, table.Table)
	}

	if !slices.Equal(actual, table.PrimaryKey) {
		return fmt.Errorf("primary key mismatch for %s.%s: configured %v, actual %v",
			table.Schema, table.Table, table.PrimaryKey, actual)
	}
	return nil
}

func validateIdentifier(name, field string) error {
	if name == "" || strings.TrimSpace(name) == "" {
		return fmt.Errorf("%s cannot be empty", field)
	}

	if strings.TrimSpace(name) != name {
		return fmt.Errorf("%s must not contain leading or trailing whitespace", field)
	}

	return nil
}
