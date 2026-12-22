package auth

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/internal/response"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/utils"
)

type Handler struct {
	tokenService  *OpaqueTokenService
	AuthService   *Service
	Config        *models.Config
	clientService *ClientService
}

func NewHandler(tokenService *OpaqueTokenService, service *Service, cfg *models.Config, clientSerive *ClientService) *Handler {
	return &Handler{
		tokenService:  tokenService,
		AuthService:   service,
		Config:        cfg,
		clientService: clientSerive,
	}
}

func (h *Handler) CreateUser(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	var req models.RegisterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errs.HandlerError(c, err)
		return
	}

	user, tenant, err := h.AuthService.Register(ctx, req)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	payload := gin.H{"user": user}
	if tenant != nil {
		payload["tenant"] = tenant
	}

	response.WriteSuccessResponse(c, "user created successfully", payload)
}

func (h *Handler) Login(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	var req models.LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errs.HandlerError(c, err)
		return
	}

	clientIP := c.ClientIP()
	userAgent := c.Request.UserAgent()

	loginResp, err := h.AuthService.Login(ctx, req, clientIP, userAgent)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	response.WriteSuccessResponse(c, "login successful", loginResp)
}

func (h *Handler) Me(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	userIDVal, exists := c.Get("user_id")
	if !exists {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	userID, ok := userIDVal.(uuid.UUID)
	if !ok {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	user, err := h.AuthService.GetByID(ctx, userID)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	tenants, err := h.AuthService.GetUserTenants(ctx, userID)
	if err != nil {
		errs.HandlerError(c, err)
		return
	}

	response.WriteSuccessResponse(c, "ok", gin.H{
		"user":    user,
		"tenants": tenants,
	})
}

func (h *Handler) Refresh(c *gin.Context) {
	var req models.RefreshRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, response.ErrResp(http.StatusBadRequest, err.Error()))
		return
	}

	pair, err := h.tokenService.RefreshAccessToken(c.Request.Context(), req.RefreshToken, c.ClientIP(), c.Request.UserAgent())
	if err != nil {
		if errors.Is(err, errs.ErrInvalidToken) || errors.Is(err, errs.ErrRefreshReuseDetected) {
			c.JSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid or expired refresh token"))
			return
		}

		errs.HandlerError(c, err)
		return
	}

	response.WriteSuccessResponse(c, "tokens refreshed successfully", pair)
}

func (h *Handler) Logout(c *gin.Context) {
	userIDAny, exists := c.Get(consts.UserID)
	if !exists {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	var userID uuid.UUID
	switch v := userIDAny.(type) {
	case uuid.UUID:
		userID = v
	case string:
		parsed, err := utils.ParseUUID(v, "user id")
		if err != nil {
			errs.HandlerError(c, err)
			return
		}
		userID = parsed
	default:
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}
	if userID == uuid.Nil {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	if err := h.tokenService.RevokeAllUserTokens(c.Request.Context(), userID); err != nil {
		errs.HandlerError(c, err)
		return
	}

	response.WriteEmptySuccessResponse(c, "logged out")
}

func (h *Handler) IssueServiceToken(c *gin.Context) {
	ctx := c.Request.Context()

	var req models.ServiceTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errs.HandlerError(c, errs.ErrInvalidRequest)
		return
	}
	parsedClientID, err := utils.ParseUUID(req.ClientID, "client ID")
	if err != nil {
		errs.HandlerError(c, errs.ErrMissingID)
		return
	}

	token, expiresAt, err := h.clientService.IssueToken(ctx, parsedClientID, req.ClientSecret)
	if err != nil {
		errs.HandlerError(c, errs.ErrUnauthorized)
		return
	}

	response.WriteSuccessResponse(
		c,
		"service token issued",
		models.ServiceTokenResponse{
			AccessToken: token,
			ExpiresAt:   expiresAt,
		},
	)
}

func (h *Handler) SelectTenant(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	var req models.SelectTenantRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errs.HandlerError(c, err)
		return
	}

	resp, err := h.AuthService.SelectTenant(ctx, req, c.ClientIP(), c.Request.UserAgent())
	if err != nil {
		errs.HandlerError(c, err)
		return
	}
	response.WriteSuccessResponse(c, "tenant selected", resp)
}
