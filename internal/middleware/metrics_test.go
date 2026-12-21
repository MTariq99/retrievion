package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestMetricsAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name           string
		configured     string
		header         string
		expectedStatus int
	}{
		{
			name:           "valid token",
			configured:     "secret-token",
			header:         "Bearer secret-token",
			expectedStatus: http.StatusOK,
		},
		{
			name:           "missing token",
			configured:     "secret-token",
			header:         "",
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "invalid token",
			configured:     "secret-token",
			header:         "Bearer wrong-token",
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "missing bearer prefix",
			configured:     "secret-token",
			header:         "secret-token",
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "empty configured token",
			configured:     "",
			header:         "Bearer secret-token",
			expectedStatus: http.StatusServiceUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()

			router.GET(
				"/metrics",
				MetricsAccess(tt.configured),
				func(c *gin.Context) {
					c.Status(http.StatusOK)
				},
			)

			req := httptest.NewRequest(
				http.MethodGet,
				"/metrics",
				nil,
			)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tt.expectedStatus {
				t.Fatalf(
					"expected status %d, got %d",
					tt.expectedStatus,
					rec.Code,
				)
			}
		})
	}
}
