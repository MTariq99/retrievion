package sources

import "github.com/gin-gonic/gin"

// RegisterRoutes registers all source endpoints.
func (h *Handler) RegisterRoutes(r *gin.RouterGroup) {
	r.POST("/web", h.CreateWeb)
	r.POST("/database", h.CreateDatabase)
	r.GET("", h.List)
	r.GET("/:id", h.Get)
	r.DELETE("/:id", h.Remove)
	r.POST("/:id/sync", h.Sync)
	r.GET("/:id/runs", h.Runs)
}
