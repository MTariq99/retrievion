package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/mtariq99/retrievion/internal/connectors/web"
	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/credentials"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
	"go.uber.org/zap"
)

type MembershipReader interface {
	GetMembership(ctx context.Context, tenantID, userID uuid.UUID) (*models.TenantMember, error)
}

type sourceMutator interface {
	CreateSource(ctx context.Context, s *models.DataSource) error
	DeleteSource(ctx context.Context, tenantID, id uuid.UUID) error
	EnqueueRun(ctx context.Context, tenantID, sourceID uuid.UUID, requestedBy *uuid.UUID) (uuid.UUID, error)
	SaveCredentials(ctx context.Context, tenantID, sourceID uuid.UUID, ciphertext []byte, keyVersion string) error
	CreateDatabaseSourceWithCredentials(ctx context.Context, source *models.DataSource, ciphertext []byte, keyVersion string) (uuid.UUID, error)
}
type sourceReader interface {
	GetSource(ctx context.Context, tenantID, id uuid.UUID) (*models.DataSource, error)
	ListSources(ctx context.Context, tenantID uuid.UUID, page, limit int) ([]*models.DataSource, int64, error)
	ListRuns(ctx context.Context, tenantID, sourceID uuid.UUID, page, limit int) ([]*models.SyncRun, int64, error)
}

type Service struct {
	sourceMutator sourceMutator
	sourceReader  sourceReader
	logger        *zap.Logger
	config        *models.Config
	users         MembershipReader
	encryptor     credentials.Encryptor
}

func NewService(repo *Repository, logger *zap.Logger, config *models.Config, usersRepo MembershipReader, encryptor credentials.Encryptor,
) *Service {
	return &Service{
		sourceMutator: repo,
		sourceReader:  repo,
		logger:        logger,
		config:        config,
		users:         usersRepo,
		encryptor:     encryptor,
	}
}

func (s *Service) CreateWebSource(ctx context.Context, tenantID, userID uuid.UUID, req models.CreateWebSourceRequest) (*models.DataSource, error) {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > consts.MaxNameLen {
		return nil, fmt.Errorf("%w: name must be 1-%d characters", errs.ErrValidation, consts.MaxNameLen)
	}
	if len(req.URLs) == 0 || len(req.URLs) > consts.MaxURLsPerSource {
		return nil, fmt.Errorf("%w: provide 1-%d urls", errs.ErrValidation, consts.MaxURLsPerSource)
	}
	if req.SyncIntervalSeconds != nil && *req.SyncIntervalSeconds < consts.MinSyncInterval {
		return nil, fmt.Errorf("%w: sync_interval_seconds must be at least %d", errs.ErrValidation, consts.MinSyncInterval)
	}

	seen := map[string]bool{}
	urls := make([]string, 0, len(req.URLs))
	for _, raw := range req.URLs {
		u, err := web.ValidateURL(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errs.ErrValidation, err)
		}
		n := normalizeURL(u)
		if !seen[n] {
			seen[n] = true
			urls = append(urls, n)
		}
	}
	cfg, _ := json.Marshal(models.WebSourceConfig{URLs: urls})

	src := &models.DataSource{
		ID: uuid.New(), TenantID: tenantID, Type: consts.SourceTypeWeb, Name: name,
		Config: cfg, SyncIntervalSeconds: req.SyncIntervalSeconds, CreatedBy: userID,
	}
	if err := s.sourceMutator.CreateSource(ctx, src); err != nil {
		return nil, err
	}
	if _, err := s.sourceMutator.EnqueueRun(ctx, tenantID, src.ID, &userID); err != nil {
		return nil, err
	}
	return s.sourceReader.GetSource(ctx, tenantID, src.ID)
}

func normalizeURL(u *url.URL) string {
	c := *u
	c.Scheme = strings.ToLower(c.Scheme)
	c.Host = strings.ToLower(c.Host)
	c.Fragment = ""
	if c.Path == "/" {
		c.Path = ""
	}
	return c.String()
}

func (s *Service) ListSources(ctx context.Context, tenantID, userID uuid.UUID, page, limit int) ([]*models.DataSource, int64, error) {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return nil, 0, err
	}
	return s.sourceReader.ListSources(ctx, tenantID, page, limit)
}

func (s *Service) GetSource(ctx context.Context, tenantID, userID, id uuid.UUID) (*models.DataSource, error) {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return nil, err
	}
	return s.sourceReader.GetSource(ctx, tenantID, id)
}

func (s *Service) DeleteSource(ctx context.Context, tenantID, userID, id uuid.UUID) error {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return err
	}
	return s.sourceMutator.DeleteSource(ctx, tenantID, id)
}

func (s *Service) TriggerSync(ctx context.Context, tenantID, userID, id uuid.UUID) (uuid.UUID, error) {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return uuid.Nil, err
	}
	if _, err := s.sourceReader.GetSource(ctx, tenantID, id); err != nil {
		return uuid.Nil, err
	}
	return s.sourceMutator.EnqueueRun(ctx, tenantID, id, &userID)
}

func (s *Service) ListRuns(ctx context.Context, tenantID, userID, id uuid.UUID, page, limit int) ([]*models.SyncRun, int64, error) {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return nil, 0, err
	}
	if _, err := s.sourceReader.GetSource(ctx, tenantID, id); err != nil {
		return nil, 0, err
	}

	return s.sourceReader.ListRuns(ctx, tenantID, id, page, limit)
}

func (s *Service) authorizeTenant(ctx context.Context, userID, tenantID uuid.UUID) error {
	if userID == uuid.Nil || tenantID == uuid.Nil {
		return errs.ErrUnauthorized
	}

	membership, err := s.users.GetMembership(ctx, tenantID, userID)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return errs.ErrUnauthorized
		}
		return fmt.Errorf("verify tenant membership: %w", err)
	}

	if membership == nil || membership.TenantID != tenantID || membership.UserID != userID {
		return errs.ErrUnauthorized
	}

	return nil
}
