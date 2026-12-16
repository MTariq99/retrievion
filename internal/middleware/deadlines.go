package middleware

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// WithDeadlines overrides the server-wide read/write timeouts for one route.
// A zero duration leaves that deadline unchanged.
func WithDeadlines(read, write time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		rc := http.NewResponseController(c.Writer)
		if read > 0 {
			_ = rc.SetReadDeadline(time.Now().Add(read))
		}
		if write > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(write))
		}
		c.Next()
	}
}
