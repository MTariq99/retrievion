package tenants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
	"github.com/mtariq99/retrievion/utils"
)

type UserReader interface {
	FindUserByID(ctx context.Context, id uuid.UUID) (*models.User, error)
	FindUserByEmail(ctx context.Context, email string) (*models.User, error)
	GetMembership(ctx context.Context, tenantID, userID uuid.UUID) (*models.TenantMember, error)
}
type InvitationPublisher interface {
	PublishInvitation(ctx context.Context, messageID string, body []byte) error
}
type TenantMutation interface {
	CreateTenantInvitations(ctx context.Context, tenantID, invitedBy uuid.UUID, invites []models.NewInvitation, expiresAt time.Time, outbox []models.OutboxMessage) error
	AcceptInvitation(ctx context.Context, userID uuid.UUID, email string, tokenHash []byte) error
	ResendInvitations(ctx context.Context, tenantID uuid.UUID, invitedBy uuid.UUID, invites []models.ResendInvitation, expiresAt time.Time, outbox []models.OutboxMessage) error
}
type TenantService struct {
	userReader    UserReader
	TenantMutator TenantMutation
	Cfg           *models.Config
	publisher     InvitationPublisher
}

func NewTenantService(cfg *models.Config, userReader UserReader, repo *TenantRepository, publisher InvitationPublisher) *TenantService {
	return &TenantService{
		userReader:    userReader,
		TenantMutator: repo,
		Cfg:           cfg,
		publisher:     publisher,
	}
}

func (ts *TenantService) InviteUsers(ctx context.Context, ownerTenantID, userID uuid.UUID, req *models.InviteUsers) error {
	if ownerTenantID == uuid.Nil {
		return errs.ErrTenantIDRequired
	}
	if userID == uuid.Nil {
		return errs.ErrIDRequired
	}
	if req == nil || len(req.Users) == 0 {
		return errs.ErrInvalidInvitation
	}

	membership, err := ts.userReader.GetMembership(ctx, ownerTenantID, userID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return errs.ErrUnauthorized
		}
		return fmt.Errorf("verify tenant membership: %w", err)
	}

	if membership == nil ||
		membership.TenantID != ownerTenantID ||
		membership.UserID != userID ||
		membership.Role != consts.RoleOwner {
		return errs.ErrUnauthorized
	}

	seen := make(map[string]struct{}, len(req.Users))
	invites := make([]models.PendingInvite, 0, len(req.Users))

	for _, u := range req.Users {
		addr, err := mail.ParseAddress(strings.TrimSpace(u.Email))
		if err != nil {
			return errs.ErrInvalidInvitation
		}

		email := strings.ToLower(addr.Address)
		existingUser, err := ts.userReader.FindUserByEmail(ctx, email)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return fmt.Errorf("check invitee account: %w", err)
		}

		if existingUser != nil {
			existingMembership, err := ts.userReader.GetMembership(ctx, ownerTenantID, existingUser.ID)
			if err == nil && existingMembership != nil {
				return errs.ErrInvalidInvitation
			}
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return fmt.Errorf("check existing tenant membership: %w", err)
			}
		}
		role := consts.Role(strings.TrimSpace(u.Role))

		switch role {
		case consts.RoleAdmin, consts.RoleMember, consts.RoleViewer:
		default:
			return errs.ErrInvalidInvitation
		}

		if _, dup := seen[email]; dup {
			return errs.ErrInvalidInvitation
		}
		seen[email] = struct{}{}

		token, err := utils.GenerateToken()
		if err != nil {
			return fmt.Errorf("generate invitation token: %w", err)
		}

		invites = append(invites, models.PendingInvite{
			Name:  u.Name,
			Email: email,
			Role:  role,
			Token: token,
			Hash:  utils.HashTokenBytes(token),
		})
	}

	expiresAt := time.Now().UTC().Add(consts.InvitationTTL)

	rows := make([]models.NewInvitation, len(invites))
	msgs := make([]models.OutboxMessage, len(invites))

	for i, inv := range invites {
		rows[i] = models.NewInvitation{
			Name:      inv.Name,
			Email:     inv.Email,
			Role:      inv.Role,
			TokenHash: inv.Hash,
		}

		msg := models.InvitationEmailMessage{
			MessageID:     uuid.NewString(),
			TenantID:      ownerTenantID,
			Name:          inv.Name,
			Email:         inv.Email,
			Role:          inv.Role,
			WorkspaceName: membership.TenantName,
			Token:         inv.Token,
			CreatedAt:     time.Now().UTC(),
		}

		body, err := json.Marshal(msg)
		if err != nil {
			return fmt.Errorf("encode invitation for %s: %w", inv.Email, err)
		}

		msgs[i] = models.OutboxMessage{
			ID:      msg.MessageID,
			Kind:    consts.OutBoxInvitationEventType,
			Payload: body,
		}
	}

	if err := ts.TenantMutator.CreateTenantInvitations(ctx, ownerTenantID, userID, rows, expiresAt, msgs); err != nil {
		return fmt.Errorf("create invitations: %w", err)
	}

	return nil
}

func (ts *TenantService) AcceptInvitation(ctx context.Context, userID uuid.UUID, req *models.AcceptInvitationRequest) error {
	if userID == uuid.Nil {
		return errs.ErrUnauthorized
	}

	if req == nil || strings.TrimSpace(req.Token) == "" {
		return errs.ErrInvalidInvitationToken
	}

	user, err := ts.userReader.FindUserByID(ctx, userID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return errs.ErrUnauthorized
		}

		return fmt.Errorf("find authenticated user: %w", err)
	}

	if user == nil || strings.TrimSpace(user.Email) == "" {
		return errs.ErrUnauthorized
	}

	tokenHash := utils.HashTokenBytes(req.Token)

	if err := ts.TenantMutator.AcceptInvitation(ctx, userID, user.Email, tokenHash); err != nil {
		return fmt.Errorf("accept tenant invitation: %w", err)
	}

	return nil
}

func (ts *TenantService) ResendInvitations(ctx context.Context, tenantID uuid.UUID, userID uuid.UUID, req *models.ResendInvitationsRequest) error {
	if tenantID == uuid.Nil {
		return errs.ErrTenantIDRequired
	}
	if userID == uuid.Nil {
		return errs.ErrIDRequired
	}
	if req == nil || len(req.Emails) == 0 {
		return errs.ErrInvalidInvitation
	}

	membership, err := ts.userReader.GetMembership(ctx, tenantID, userID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return errs.ErrUnauthorized
		}
		return fmt.Errorf("verify tenant membership: %w", err)
	}

	if membership == nil || membership.TenantID != tenantID || membership.UserID != userID || membership.Role != consts.RoleOwner {
		return errs.ErrUnauthorized
	}

	seen := make(map[string]struct{}, len(req.Emails))
	invites := make([]models.PendingInvite, 0, len(req.Emails))

	for _, rawEmail := range req.Emails {
		addr, err := mail.ParseAddress(strings.TrimSpace(rawEmail))
		if err != nil {
			return errs.ErrInvalidInvitation
		}

		email := strings.ToLower(addr.Address)

		if _, exists := seen[email]; exists {
			return errs.ErrInvalidInvitation
		}
		seen[email] = struct{}{}

		token, err := utils.GenerateToken()
		if err != nil {
			return fmt.Errorf("generate invitation token: %w", err)
		}

		invites = append(invites, models.PendingInvite{
			Email: email,
			Token: token,
			Hash:  utils.HashTokenBytes(token),
		})
	}

	expiresAt := time.Now().UTC().Add(consts.InvitationTTL)

	rows := make([]models.ResendInvitation, len(invites))
	msgs := make([]models.OutboxMessage, len(invites))

	for i, inv := range invites {
		rows[i] = models.ResendInvitation{
			Email:     inv.Email,
			TokenHash: inv.Hash,
		}

		msg := models.InvitationEmailMessage{
			MessageID:     uuid.NewString(),
			TenantID:      tenantID,
			Name:          inv.Name,
			Role:          inv.Role,
			Email:         inv.Email,
			WorkspaceName: membership.TenantName,
			Token:         inv.Token,
			CreatedAt:     time.Now().UTC(),
		}

		body, err := json.Marshal(msg)
		if err != nil {
			return fmt.Errorf("encode invitation for %s: %w", inv.Email, err)
		}

		msgs[i] = models.OutboxMessage{
			ID:      msg.MessageID,
			Kind:    consts.OutBoxInvitationEventType,
			Payload: body,
		}
	}

	if err := ts.TenantMutator.ResendInvitations(ctx, tenantID, userID, rows, expiresAt, msgs); err != nil {
		return fmt.Errorf("resend invitations: %w", err)
	}

	return nil
}
