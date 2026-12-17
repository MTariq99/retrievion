package errs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestHTTPStatus(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{
			name: "database timeout",
			err:  fmt.Errorf("%w: query timed out", ErrDatabaseTimeout),
			want: http.StatusGatewayTimeout,
		},
		{
			name: "LLM timeout",
			err:  fmt.Errorf("%w: provider timed out", ErrLLMTimeout),
			want: http.StatusGatewayTimeout,
		},
		{
			name: "generic deadline exceeded",
			err:  context.DeadlineExceeded,
			want: http.StatusRequestTimeout,
		},
		{
			name: "source validation",
			err:  ErrSourceValidation,
			want: http.StatusBadRequest,
		},
		{
			name: "wrapped source validation",
			err:  fmt.Errorf("validate source: %w", ErrSourceValidation),
			want: http.StatusBadRequest,
		},
		{
			name: "invalid URL",
			err:  ErrInvalidURL,
			want: http.StatusBadRequest,
		},
		{
			name: "blocked address",
			err:  ErrBlockedAddress,
			want: http.StatusForbidden,
		},
		{
			name: "document corrupt",
			err:  ErrDocumentCorrupt,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "wrapped document corrupt",
			err:  fmt.Errorf("parse document: %w", ErrDocumentCorrupt),
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "nil error",
			err:  nil,
			want: http.StatusOK,
		},
		{
			name: "unknown error",
			err:  errors.New("unexpected failure"),
			want: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HTTPStatus(tt.err); got != tt.want {
				t.Errorf("HTTPStatus(%v) = %d, want %d", tt.err, got, tt.want)
			}
		})
	}
}
