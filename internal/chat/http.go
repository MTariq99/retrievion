package chat

import "github.com/gin-gonic/gin"

type RouteGroups struct {
	Base          *gin.RouterGroup
	WriteDeadline *gin.RouterGroup
}

func (h *Handler) RegisterRoutes(routes RouteGroups) {
	conversations := routes.Base.Group("/conversations")
	conversations.POST("", h.CreateConversation)
	conversations.GET("", h.ListConversations)
	conversations.GET("/:id", h.GetConversation)
	conversations.DELETE("/:id", h.DeleteConversation)
	routes.WriteDeadline.POST("/conversations/messages", h.Chat)
	routes.WriteDeadline.POST("/conversations/:id/stream", h.StreamChat)
}
