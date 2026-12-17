package errs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/go-playground/validator/v10"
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

func TestHTTPStatus_RequestBindingErrors(t *testing.T) {
	type request struct {
		Email string `validate:"required,email"`
	}

	validate := validator.New()
	validationErr := validate.Struct(request{})

	var syntaxErr error
	syntaxErr = &json.SyntaxError{Offset: 1}

	var typeErr error
	typeErr = &json.UnmarshalTypeError{Value: "string", Type: nil}

	tests := []struct {
		name string
		err  error
	}{
		{"validation error", validationErr},
		{"malformed JSON", syntaxErr},
		{"JSON type mismatch", typeErr},
		{"empty request body", io.EOF},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HTTPStatus(tt.err); got != http.StatusBadRequest {
				t.Errorf("HTTPStatus() = %d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}
