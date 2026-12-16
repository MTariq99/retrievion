package ingestion

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
)

const maxDatabaseRecordBytes int64 = 1 << 20 // 1 MiB

type DatabaseJSONParser struct {
	maxBytes int64
}

type databaseRecordEnvelope struct {
	Table string                     `json:"table"`
	Row   map[string]json.RawMessage `json:"row"`
}

func NewDatabaseJSONParser() *DatabaseJSONParser {
	return &DatabaseJSONParser{maxBytes: maxDatabaseRecordBytes}
}

func (p *DatabaseJSONParser) Parse(ctx context.Context, r io.Reader, _ string) (*models.ParsedDocument, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := readAllLimited(r, p.maxBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: read database record: %w", errs.ErrPermanent, err)
	}

	var record databaseRecordEnvelope
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&record); err != nil {
		return nil, fmt.Errorf("%w: invalid database record JSON: %v", errs.ErrPermanent, err)
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("%w: database record contains multiple JSON values", errs.ErrPermanent)
		}
		return nil, fmt.Errorf("%w: invalid trailing database record data: %v", errs.ErrPermanent, err)
	}

	table := strings.TrimSpace(record.Table)
	if table == "" {
		return nil, fmt.Errorf("%w: database record has no table name", errs.ErrPermanent)
	}
	if len(record.Row) == 0 {
		return nil, fmt.Errorf("%w: database record has no columns", errs.ErrPermanent)
	}

	columns := make([]string, 0, len(record.Row))
	for column := range record.Row {
		if strings.TrimSpace(column) == "" {
			return nil, fmt.Errorf("%w: database record contains an empty column name", errs.ErrPermanent)
		}
		columns = append(columns, column)
	}
	sort.Strings(columns)

	var content strings.Builder
	fmt.Fprintf(&content, "Table: %s", table)

	for _, column := range columns {
		value, err := formatDatabaseValue(record.Row[column])
		if err != nil {
			return nil, fmt.Errorf("%w: invalid value for column %q: %v", errs.ErrPermanent, column, err)
		}
		fmt.Fprintf(&content, "\n%s: %s", column, value)
	}

	doc := models.NewParsedDocument([]models.Section{
		{
			Title:   table,
			Content: content.String(),
		},
	}, nil)

	if err := doc.Validate(); err != nil {
		return nil, fmt.Errorf("%w: invalid parsed database record: %v", errs.ErrPermanent, err)
	}

	return doc, nil
}

func formatDatabaseValue(raw json.RawMessage) (string, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}

	if text, ok := value.(string); ok {
		return text, nil
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
