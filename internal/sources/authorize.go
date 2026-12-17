package sources

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
)

// authorizeManage allows tenant owners and admins only.
func (s *Service) authorizeManage(ctx context.Context, userID, tenantID uuid.UUID) error {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return err // not a member at all
	}
	m, err := s.users.GetMembership(ctx, tenantID, userID)
	if err != nil {
		return fmt.Errorf("verify tenant membership: %w", err)
	}
	if m.Role != consts.RoleOwner && m.Role != consts.RoleAdmin {
		return errs.ErrForbidden
	}
	return nil
}
