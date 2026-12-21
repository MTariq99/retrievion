package tenants

import "github.com/gin-gonic/gin"

type RouteGroups struct {
	Invitations      *gin.RouterGroup
	AcceptInvitation *gin.RouterGroup
}

func (h *TenantHandler) RegisterRoutes(routes RouteGroups) {
	routes.Invitations.POST("", h.InviteUsers)
	routes.Invitations.POST("/resend", h.ResendInvitations)
	routes.AcceptInvitation.POST("/accept", h.AcceptInvitation)
}
