package http

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/mtariq99/retrievion/internal/auth"
	"github.com/mtariq99/retrievion/internal/chat"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/document"
	"github.com/mtariq99/retrievion/internal/middleware"
	"github.com/mtariq99/retrievion/internal/sources"
	"github.com/mtariq99/retrievion/internal/tenants"
	"github.com/mtariq99/retrievion/models"
)

type Handler struct {
	logger         *zap.Logger
	phantom        *middleware.PhantomTokenMiddleware
	Auth           *auth.Handler
	document       *document.Handler
	chat           *chat.Handler
	TenantHandler  *tenants.TenantHandler
	sourcesHandler *sources.Handler
	metricsToken   string
}

func NewHandler(
	logger *zap.Logger,
	phantom *middleware.PhantomTokenMiddleware,
	AuthHandler *auth.Handler,
	documentHandler *document.Handler,
	chatHandler *chat.Handler,
	th *tenants.TenantHandler,
	sourcesHandler *sources.Handler,
	cfg *models.Config,
) *Handler {
	return &Handler{
		logger:         logger,
		phantom:        phantom,
		Auth:           AuthHandler,
		document:       documentHandler,
		chat:           chatHandler,
		TenantHandler:  th,
		sourcesHandler: sourcesHandler,
		metricsToken:   cfg.Observability.MetricsToken,
	}
}

func (h *Handler) RegisterRoutes(r *gin.Engine) {
	// Health
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	r.GET("/metrics", middleware.MetricsAccess(h.metricsToken), gin.WrapH(promhttp.Handler()))

	authPublic := r.Group("/auth")
	authLogout := r.Group("/auth", h.phantom.AuthenticateOpaqueTokenWithoutTenant(), middleware.RequireUserToken())

	api := r.Group("/api/v1")

	api.Use(h.phantom.AuthenticateOpaqueToken())
	api.Use(middleware.RequireUserToken())
	api.Use(middleware.RequireAuth())

	h.Auth.RegisterRoutes(auth.RouteGroups{
		Public:        authPublic,
		Logout:        authLogout,
		Authenticated: api,
	})

	documentBase := api.Group("/documents")
	documentUpload := api.Group("/documents", middleware.WithDeadlines(consts.UploadReadDeadline, consts.UploadWriteDeadline))
	h.document.RegisterRoutes(document.RouteGroups{
		Base:   documentBase,
		Upload: documentUpload,
	})

	chatBase := api.Group("/chat")
	chatWrite := api.Group("/chat", middleware.WithDeadlines(0, consts.ChatWriteDeadline))
	h.chat.RegisterRoutes(chat.RouteGroups{
		Base:          chatBase,
		WriteDeadline: chatWrite,
	})

	tenantInvitations := api.Group("/tenants/invitations")
	tenantInvitationAcceptance := r.Group("/api/v1/tenants/invitations", h.phantom.AuthenticateOpaqueTokenWithoutTenant(), middleware.RequireUserToken())
	h.TenantHandler.RegisterRoutes(tenants.RouteGroups{
		Invitations:      tenantInvitations,
		AcceptInvitation: tenantInvitationAcceptance,
	})
	h.sourcesHandler.RegisterRoutes(api.Group("/sources"))
}
