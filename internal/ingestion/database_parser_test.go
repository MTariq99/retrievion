package ingestion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mtariq99/retrievion/internal/errs"
)

func TestDatabaseJSONParserParse(t *testing.T) {
	parser := NewDatabaseJSONParser()

	input := `{
		"table": "orders",
		"row": {
			"order_id": 501,
			"tenant_id": 10,
			"amount": 250.75,
			"status": "paid"
		}
	}`

	doc, err := parser.Parse(context.Background(), strings.NewReader(input), "")
	if err != nil {
		t.Fatal(err)
	}

	if err := doc.Validate(); err != nil {
		t.Fatalf("invalid parsed document: %v", err)
	}

	if len(doc.Sections) != 1 {
		t.Fatalf("got %d sections, want 1", len(doc.Sections))
	}

	if doc.Sections[0].Title != "orders" {
		t.Fatalf("got title %q, want orders", doc.Sections[0].Title)
	}

	expected := "Table: orders\namount: 250.75\norder_id: 501\nstatus: paid\ntenant_id: 10"
	if doc.Sections[0].Content != expected {
		t.Fatalf("unexpected content:\n%s", doc.Sections[0].Content)
	}
}

func TestDatabaseJSONParserRejectsInvalidInput(t *testing.T) {
	parser := NewDatabaseJSONParser()

	tests := []struct {
		name  string
		input string
	}{
		{"invalid JSON", `{"table":`},
		{"missing table", `{"row":{"id":1}}`},
		{"missing row", `{"table":"users"}`},
		{"empty row", `{"table":"users","row":{}}`},
		{"multiple JSON values", `{"table":"users","row":{"id":1}} {}`},
		{"trailing invalid data", `{"table":"users","row":{"id":1}} garbage`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parser.Parse(context.Background(), strings.NewReader(tt.input), "")
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errors.Is(err, errs.ErrPermanent) {
				t.Fatalf("expected ErrPermanent, got %v", err)
			}
		})
	}
}

func TestDatabaseJSONParserRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := NewDatabaseJSONParser().Parse(
		ctx,
		strings.NewReader(`{"table":"users","row":{"id":1}}`),
		"",
	)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
