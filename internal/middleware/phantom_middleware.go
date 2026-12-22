package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/gin-gonic/gin"
	"github.com/mtariq99/retrievion/internal/auth"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/enums"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/internal/response"
	"go.uber.org/zap"
)

type PhantomTokenMiddleware struct {
	opaqueService *auth.OpaqueTokenService
	logger        *zap.Logger
}

func NewPhantomTokenMiddleware(opaqueService *auth.OpaqueTokenService, logger *zap.Logger) *PhantomTokenMiddleware {
	return &PhantomTokenMiddleware{
		opaqueService: opaqueService,
		logger:        logger,
	}
}

func (m *PhantomTokenMiddleware) AuthenticateOpaqueToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.Request.Header.Get("Authorization")
		if len(authHeader) == 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "missing authorization token"))
			return
		}

		tokenParts := strings.Split(authHeader, " ")
		if len(tokenParts) != 2 || strings.ToUpper(tokenParts[0]) != "BEARER" || tokenParts[1] == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid authorization token format"))
			return
		}

		opaqueToken := tokenParts[1]

		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()

		introspection, err := m.opaqueService.IntrospectToken(ctx, opaqueToken)
		if err != nil {
			m.logger.Error("token introspection infrastructure failure", zap.Error(err), zap.String("path", c.Request.URL.Path))

			c.AbortWithStatusJSON(http.StatusServiceUnavailable, response.ErrResp(http.StatusServiceUnavailable, "authentication service temporarily unavailable"))
			return
		}

		if introspection == nil || !introspection.Active {
			m.logger.Warn("token is inactive", zap.String("path", c.Request.URL.Path))

			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid or expired token"))
			return
		}

		if introspection.IsService {
			if introspection.TokenType != "service" || introspection.ClientID == "" {
				c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid service token"))
				return
			}
		} else {
			if introspection.TokenType != "access" || introspection.UserID == uuid.Nil || introspection.TenantID == uuid.Nil {
				c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid access token"))
				return
			}

			if err := m.opaqueService.ValidateUserTenantMembership(ctx, introspection.TenantID, introspection.UserID); err != nil {
				if errors.Is(err, errs.ErrNotFound) {
					m.logger.Warn("user tenant membership not found", zap.Error(err))
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
						"error": "unauthorized",
					})
					return
				}

				status := errs.HTTPStatus(err)

				m.logger.Error("failed to validate user tenant membership", zap.Error(err), zap.Int("status", status))

				c.AbortWithStatusJSON(status, gin.H{
					"error": "failed to validate tenant membership",
				})
				return
			}
		}

		c.Set(consts.OpaqueTokenID, opaqueToken)
		c.Set(consts.UserID, introspection.UserID)
		c.Set(consts.UserEmail, introspection.UserEmail)
		c.Set(consts.TenantID, introspection.TenantID)
		c.Set(consts.IsService, introspection.IsService)
		c.Set(consts.ClientID, introspection.ClientID)
		c.Set(consts.UserRole, enums.UserRole(introspection.UserRole))
		c.Set(consts.Scopes, introspection.Scopes)

		c.Next()
	}
}

func (m *PhantomTokenMiddleware) AuthenticateOpaqueTokenWithoutTenant() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.Request.Header.Get("Authorization")
		if len(authHeader) == 0 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "missing authorization token"))
			return
		}

		tokenParts := strings.Split(authHeader, " ")
		if len(tokenParts) != 2 || strings.ToUpper(tokenParts[0]) != "BEARER" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid authorization token format"))
			return
		}

		opaqueToken := tokenParts[1]

		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()

		introspection, err := m.opaqueService.IntrospectToken(ctx, opaqueToken)
		if err != nil || introspection == nil || !introspection.Active {
			m.logger.Warn("token introspection failed", zap.Error(err), zap.String("path", c.Request.URL.Path))

			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid or expired token"))
			return
		}

		if introspection.IsService || introspection.TokenType != "access" || introspection.UserID == uuid.Nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.ErrResp(http.StatusUnauthorized, "invalid user access token"))
			return
		}

		c.Set(consts.OpaqueTokenID, opaqueToken)
		c.Set(consts.UserID, introspection.UserID)
		c.Set(consts.UserEmail, introspection.UserEmail)
		c.Set(consts.TenantID, introspection.TenantID)
		c.Set(consts.IsService, false)
		c.Set(consts.ClientID, introspection.ClientID)
		c.Set(consts.UserRole, enums.UserRole(introspection.UserRole))
		c.Set(consts.Scopes, introspection.Scopes)

		c.Next()
	}
}
