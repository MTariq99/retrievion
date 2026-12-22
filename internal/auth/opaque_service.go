package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/enums"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
)

type OpaqueTokenStore interface {
	SaveToken(ctx context.Context, token *models.OpaqueToken) error
	GetToken(ctx context.Context, tokenID string) (*models.OpaqueToken, error)
	RevokeToken(ctx context.Context, tokenID string) error
	RevokeAllUserTokens(ctx context.Context, userID uuid.UUID) error
	ReleaseToken(ctx context.Context, tokenID string) error
	ConsumeToken(ctx context.Context, tokenID string, userID uuid.UUID) (*models.OpaqueToken, error)
	ConsumedAt(ctx context.Context, tokenID string) (time.Time, bool, error)
	GetUserTokenGeneration(ctx context.Context, userID uuid.UUID) (int64, error)
	IncrementUserTokenGeneration(ctx context.Context, userID uuid.UUID) (int64, error)
}
type TenantMembershipReader interface {
	GetMembership(ctx context.Context, tenantID uuid.UUID, userID uuid.UUID) (*models.TenantMember, error)
}

type OpaqueTokenService struct {
	redis      OpaqueTokenStore
	config     *TokenConfig
	membership TenantMembershipReader
}

type TokenConfig struct {
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
	TokenPrefix     string
}

func NewTokenConfig() *TokenConfig {
	return &TokenConfig{
		AccessTokenTTL:  consts.AccessTokenTTL,
		RefreshTokenTTL: consts.RefreshTokenTTL,
		TokenPrefix:     consts.TokenPrefix,
	}
}

func NewOpaqueTokenService(redis OpaqueTokenStore, config *TokenConfig, membership TenantMembershipReader) *OpaqueTokenService {
	if config == nil {
		config = NewTokenConfig()
	}
	return &OpaqueTokenService{
		redis:      redis,
		config:     config,
		membership: membership,
	}
}

func (s *OpaqueTokenService) GenerateTokenPair(ctx context.Context, user *models.User, tenantID uuid.UUID, clientIP, userAgent string) (*models.TokenPair, error) {
	generation, err := s.redis.GetUserTokenGeneration(ctx, user.ID)
	if err != nil {
		return nil, fmt.Errorf("get user token generation: %w", err)
	}

	return s.generateTokenPairAtGeneration(ctx, user, tenantID, clientIP, userAgent, generation)
}

func (s *OpaqueTokenService) generateOpaqueToken(ctx context.Context, user *models.User, tenantID uuid.UUID, tokenType string, ttl time.Duration, clientIP, userAgent string, generation int64) (string, error) {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", fmt.Errorf("failed to generate random token: %w", err)
	}

	tokenID := base64.URLEncoding.EncodeToString(randomBytes)
	prefix := "tok_"
	if tokenType == "refresh" {
		prefix = "rtok_"
	}
	fullToken := prefix + tokenID

	userEmail := ""
	if user.Email != "" {
		userEmail = user.Email
	}

	now := time.Now()
	opaqueToken := &models.OpaqueToken{
		TokenID:         fullToken,
		UserID:          user.ID,
		UserEmail:       userEmail,
		UserName:        user.Name,
		UserRole:        getUserRole(user),
		TokenType:       tokenType,
		ExpiresAt:       now.Add(ttl),
		IssuedAt:        now,
		Scopes:          []string{"read", "write"},
		ClientIP:        clientIP,
		UserAgent:       userAgent,
		Revoked:         false,
		TenantID:        tenantID,
		TokenGeneration: generation,
	}

	if err := s.redis.SaveToken(ctx, opaqueToken); err != nil {
		return "", fmt.Errorf("failed to save token: %w", err)
	}
	return fullToken, nil
}

func (s *OpaqueTokenService) IntrospectToken(ctx context.Context, tokenID string) (*models.IntrospectionResponse, error) {
	token, err := s.redis.GetToken(ctx, tokenID)
	if err != nil {
		if errors.Is(err, errs.ErrTokenNotFound) {
			return &models.IntrospectionResponse{Active: false}, nil
		}
		return &models.IntrospectionResponse{Active: false}, err
	}
	if token == nil {
		return &models.IntrospectionResponse{Active: false}, nil
	}

	if token.Revoked || !time.Now().Before(token.ExpiresAt) {
		return &models.IntrospectionResponse{Active: false}, nil
	}

	if !token.IsService {
		currentGeneration, err := s.redis.GetUserTokenGeneration(ctx, token.UserID)
		if err != nil {
			return &models.IntrospectionResponse{Active: false}, fmt.Errorf(
				"get user token generation during introspection: %w", err,
			)
		}

		if token.TokenGeneration != currentGeneration {
			return &models.IntrospectionResponse{Active: false}, nil
		}
	}
	return &models.IntrospectionResponse{
		Active:    true,
		UserID:    token.UserID,
		UserEmail: token.UserEmail,
		UserName:  token.UserName,
		TokenType: token.TokenType,
		ExpiresAt: token.ExpiresAt,
		IssuedAt:  token.IssuedAt,
		Scopes:    token.Scopes,
		TenantID:  token.TenantID,
		UserRole:  token.UserRole,
		IsService: token.IsService,
		ClientID:  token.ClientID,
	}, nil
}

func (s *OpaqueTokenService) RefreshAccessToken(ctx context.Context, refreshTokenID, clientIP, userAgent string) (*models.TokenPair, error) {
	introspection, err := s.IntrospectToken(ctx, refreshTokenID)
	if err != nil {
		return nil, fmt.Errorf("introspect refresh token: %w", err)
	}

	if !introspection.Active {
		return nil, errs.ErrInvalidToken
	}

	peek, err := s.redis.GetToken(ctx, refreshTokenID)
	if err != nil {
		if errors.Is(err, errs.ErrTokenNotFound) {
			return nil, errs.ErrInvalidToken
		}
		return nil, fmt.Errorf("get refresh token: %w", err)
	}

	if peek == nil {
		return nil, errs.ErrInvalidToken
	}

	if peek.TokenType != "refresh" {
		return nil, errs.ErrInvalidToken
	}

	if peek.IsService {
		return nil, errs.ErrInvalidToken
	}

	if err := s.ValidateUserTenantMembership(ctx, peek.TenantID, peek.UserID); err != nil {
		return nil, fmt.Errorf("refresh token tenant membership is invalid: %w", err)
	}

	refreshToken, err := s.redis.ConsumeToken(ctx, refreshTokenID, peek.UserID)
	if err != nil {
		if errors.Is(err, errs.ErrTokenAlreadyConsumed) {
			return nil, s.handleReplay(ctx, refreshTokenID)
		}

		if errors.Is(err, errs.ErrTokenNotFound) {
			return nil, errs.ErrInvalidToken
		}

		return nil, fmt.Errorf("consume refresh token: %w", err)
	}

	if refreshToken == nil || refreshToken.Revoked {
		return nil, errs.ErrInvalidToken
	}

	user := &models.User{
		ID:    refreshToken.UserID,
		Name:  refreshToken.UserName,
		Email: refreshToken.UserEmail,
		Role:  enums.UserRole(refreshToken.UserRole),
	}

	tokenPair, err := s.generateTokenPairAtGeneration(ctx, user, refreshToken.TenantID, clientIP, userAgent, refreshToken.TokenGeneration)
	if err != nil {
		return nil, fmt.Errorf("generate token pair: %w", err)
	}

	if err := s.RevokeToken(ctx, refreshTokenID); err != nil {
		log.Printf("failed to mark consumed refresh token revoked: %v", err)
	}

	return tokenPair, nil
}

func (s *OpaqueTokenService) RevokeToken(ctx context.Context, tokenID string) error {
	return s.redis.RevokeToken(ctx, tokenID)
}

func (s *OpaqueTokenService) RevokeAllUserTokens(ctx context.Context, userID uuid.UUID) error {
	return s.redis.RevokeAllUserTokens(ctx, userID)
}

func getUserRole(user *models.User) string {
	return string(user.Role)
}

func (s *OpaqueTokenService) GenerateServiceToken(ctx context.Context, clientID string, tenantID uuid.UUID) (string, time.Time, error) {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to generate random token: %w", err)
	}
	fullToken := "stok_" + base64.URLEncoding.EncodeToString(randomBytes)

	now := time.Now()
	expiresAt := now.Add(30 * time.Minute)

	opaqueToken := &models.OpaqueToken{
		TokenID:   fullToken,
		TokenType: "service",
		IsService: true,
		ClientID:  clientID,
		ExpiresAt: expiresAt,
		IssuedAt:  now,
		Scopes:    []string{"rag:retrieve"},
		Revoked:   false,
		TenantID:  tenantID,
	}

	if err := s.redis.SaveToken(ctx, opaqueToken); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to save service token: %w", err)
	}
	return fullToken, expiresAt, nil
}

func (s *OpaqueTokenService) ValidateUserTenantMembership(ctx context.Context, tenantID, userID uuid.UUID) error {
	if tenantID == uuid.Nil || userID == uuid.Nil {
		return fmt.Errorf("tenant and user IDs are required")
	}
	if s.membership == nil {
		return fmt.Errorf("tenant membership reader is not configured")
	}
	membership, err := s.membership.GetMembership(ctx, tenantID, userID)
	if err != nil {
		return fmt.Errorf("get tenant membership: %w", err)
	}
	if membership == nil || membership.TenantID != tenantID || membership.UserID != userID {
		return fmt.Errorf("tenant membership does not match token")
	}
	return nil
}

func classifyReplay(consumedAt, now time.Time, grace time.Duration) consts.ReplayVerdict {
	elapsed := now.Sub(consumedAt)

	if elapsed >= 0 && elapsed <= grace {
		return consts.ReplayRetry
	}

	return consts.ReplayTheft
}

func (s *OpaqueTokenService) handleReplay(ctx context.Context, tokenID string) error {
	at, ok, err := s.redis.ConsumedAt(ctx, tokenID)
	if err != nil {
		return fmt.Errorf("check refresh token consumption: %w", err)
	}
	if !ok {
		return errs.ErrInvalidToken
	}

	if classifyReplay(at, time.Now(), consts.RefreshReuseGrace) == consts.ReplayRetry {
		return errs.ErrInvalidToken
	}

	tok, err := s.redis.GetToken(ctx, tokenID)
	if err != nil {
		return fmt.Errorf("get consumed refresh token for replay response: %w", err)
	}
	if tok == nil {
		return fmt.Errorf("consumed refresh token no longer exists")
	}

	if tok.UserID == uuid.Nil {
		return fmt.Errorf("consumed refresh token has no user ID")
	}

	if err := s.redis.RevokeAllUserTokens(ctx, tok.UserID); err != nil {
		return fmt.Errorf("revoke user tokens after refresh replay: %w", err)
	}

	return errs.ErrRefreshReuseDetected
}

func (s *OpaqueTokenService) generateTokenPairAtGeneration(ctx context.Context, user *models.User, tenantID uuid.UUID, clientIP, userAgent string, generation int64) (*models.TokenPair, error) {
	accessToken, err := s.generateOpaqueToken(
		ctx,
		user,
		tenantID,
		"access",
		s.config.AccessTokenTTL,
		clientIP,
		userAgent,
		generation,
	)
	if err != nil {
		return nil, fmt.Errorf("generate access token: %w", err)
	}

	refreshToken, err := s.generateOpaqueToken(
		ctx,
		user,
		tenantID,
		"refresh",
		s.config.RefreshTokenTTL,
		clientIP,
		userAgent,
		generation,
	)
	if err != nil {
		if revokeErr := s.redis.RevokeToken(ctx, accessToken); revokeErr != nil {
			return nil, fmt.Errorf(
				"generate refresh token: %w; revoke orphan access token: %v",
				err,
				revokeErr,
			)
		}

		return nil, fmt.Errorf("generate refresh token: %w", err)
	}

	return &models.TokenPair{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(s.config.AccessTokenTTL.Seconds()),
	}, nil
}
