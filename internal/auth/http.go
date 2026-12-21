package auth

import "github.com/gin-gonic/gin"

// RouteGroups contains the router groups configured by the application.
type RouteGroups struct {
	Public        *gin.RouterGroup
	Logout        *gin.RouterGroup
	Authenticated *gin.RouterGroup
}

func (h *Handler) RegisterRoutes(routes RouteGroups) {
	routes.Public.POST("/register", h.CreateUser)
	routes.Public.POST("/login", h.Login)
	routes.Public.POST("/refresh", h.Refresh)
	routes.Public.POST("/service/token", h.IssueServiceToken)
	routes.Public.POST("/select-tenant", h.SelectTenant)
	routes.Logout.POST("/logout", h.Logout)
	routes.Authenticated.GET("/me", h.Me)
}
