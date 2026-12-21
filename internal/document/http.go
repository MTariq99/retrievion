package document

import "github.com/gin-gonic/gin"

// RouteGroups contains the router groups configured by the application.
type RouteGroups struct {
	Base   *gin.RouterGroup
	Upload *gin.RouterGroup
}

// RegisterRoutes registers all document endpoints.
func (h *Handler) RegisterRoutes(routes RouteGroups) {
	routes.Upload.POST("", h.UploadDocument)

	routes.Base.GET("", h.ListDocuments)
	routes.Base.GET("/:id", h.GetDocument)
	routes.Base.DELETE("/:id", h.DeleteDocument)
}
