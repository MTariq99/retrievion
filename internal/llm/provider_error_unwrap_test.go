package llm

import (
	"fmt"
	"testing"

	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/stretchr/testify/require"
)

func TestProviderErrorMapsToHTTPStatus(t *testing.T) {
	for code, want := range map[int]int{503: 503, 429: 429, 401: 502, 400: 502} {
		err := fmt.Errorf("generate answer: %w", &ProviderError{StatusCode: code})
		require.Equal(t, want, errs.HTTPStatus(err), "status %d", code)
	}
}
