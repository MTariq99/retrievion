package http

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/auth"
	"github.com/mtariq99/retrievion/internal/chat"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/document"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/internal/middleware"
	"github.com/mtariq99/retrievion/internal/sources"
	"github.com/mtariq99/retrievion/internal/tenants"
)

type Handler struct {
	logger         *zap.Logger
	phantom        *middleware.PhantomTokenMiddleware
	Auth           *auth.Handler
	document       *document.Handler
	chat           *chat.Handler
	TenantHandler  *tenants.TenantHandler
	sourcesHandler *sources.Handler
}

func NewHandler(logger *zap.Logger, phantom *middleware.PhantomTokenMiddleware, AuthHandler *auth.Handler, document *document.Handler, chat *chat.Handler, th *tenants.TenantHandler, sourcesHandler *sources.Handler) *Handler {
	return &Handler{
		logger:         logger,
		phantom:        phantom,
		Auth:           AuthHandler,
		document:       document,
		chat:           chat,
		TenantHandler:  th,
		sourcesHandler: sourcesHandler,
	}
}

func (h *Handler) RegisterRoutes(r *gin.Engine) {
	// Health
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))
	r.GET("/debug/sentry", func(c *gin.Context) {
		panic("Sentry integration test")
	})
	r.GET("/debug/handler-error", func(c *gin.Context) {
		errs.HandlerError(c, errors.New("centralized Sentry capture test"))
	})
	authRoutes := r.Group("/auth")
	{
		authRoutes.POST("/register", h.Auth.CreateUser)
		authRoutes.POST("/login", h.Auth.Login)
		authRoutes.POST("/refresh", h.Auth.Refresh)
		authRoutes.POST("/logout", h.phantom.ExchangeOpaqueForJWTWithoutTenant(), middleware.RequireUserToken(), h.Auth.Logout)
		authRoutes.POST("/service/token", h.Auth.IssueServiceToken)
		authRoutes.POST("/select-tenant", h.Auth.SelectTenant)
	}
	api := r.Group("/api/v1")
	api.Use(h.phantom.ExchangeOpaqueForJWT())
	api.Use(middleware.RequireUserToken())

	documents := api.Group("/documents")
	{
		documents.POST("",
			middleware.WithDeadlines(consts.UploadReadDeadline, consts.UploadWriteDeadline),
			h.document.UploadDocument)
		documents.GET("", h.document.ListDocuments)
		documents.GET("/:id", h.document.GetDocument)
		documents.DELETE("/:id", h.document.DeleteDocument)
	}

	chats := api.Group("/chat")
	{
		chats.POST("/conversations", h.chat.CreateConversation)
		chats.GET("/conversations/:id", h.chat.GetConversation)
		chats.POST("/conversations/messages",
			middleware.WithDeadlines(0, consts.ChatWriteDeadline),
			h.chat.Chat)
		chats.POST("/conversations/:id/stream",
			middleware.WithDeadlines(0, consts.ChatWriteDeadline),
			h.chat.StreamChat)
	}

	tenantsInvitations := api.Group("/tenants/invitations")
	{
		tenantsInvitations.POST("", h.TenantHandler.InviteUsers)
		tenantsInvitations.POST("/resend", h.TenantHandler.ResendInvitations)
	}

	sourceRoutes := api.Group("/sources")
	{
		sourceRoutes.POST("/web", h.sourcesHandler.CreateWeb)
		sourceRoutes.POST("/database", h.sourcesHandler.CreateDatabase)

		sourceRoutes.GET("", h.sourcesHandler.List)
		sourceRoutes.GET("/:id", h.sourcesHandler.Get)
		sourceRoutes.DELETE("/:id", h.sourcesHandler.Remove)
		sourceRoutes.POST("/:id/sync", h.sourcesHandler.Sync)
		sourceRoutes.GET("/:id/runs", h.sourcesHandler.Runs)
	}

	r.POST("/api/v1/tenants/invitations/accept", h.phantom.ExchangeOpaqueForJWTWithoutTenant(), middleware.RequireUserToken(), h.TenantHandler.AcceptInvitation)
}
