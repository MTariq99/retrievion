package ingestion

import (
	"errors"
	"fmt"
	"testing"

	"github.com/mtariq99/retrievion/internal/errs"
)

func TestIsPermanentIngestionError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "explicit permanent error",
			err:  errs.ErrPermanent,
			want: true,
		},
		{
			name: "empty document",
			err:  errs.ErrDocumentEmpty,
			want: true,
		},
		{
			name: "corrupt document",
			err:  errs.ErrDocumentCorrupt,
			want: true,
		},
		{
			name: "unsupported file type",
			err:  errs.ErrUnsupportedFileType,
			want: true,
		},
		{
			name: "document too large",
			err:  errs.ErrDocumentTooLarge,
			want: true,
		},
		{
			name: "wrapped corrupt document",
			err:  fmt.Errorf("parse PDF: %w", errs.ErrDocumentCorrupt),
			want: true,
		},
		{
			name: "temporary database failure",
			err:  errors.New("connection reset"),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPermanentIngestionError(tt.err); got != tt.want {
				t.Fatalf("isPermanentIngestionError() = %v, want %v", got, tt.want)
			}
		})
	}
}
