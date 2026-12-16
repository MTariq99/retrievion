package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/mtariq99/retrievion/internal/connectors/database"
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

func (s *Service) CreateDatabaseSource(ctx context.Context, tenantID, userID uuid.UUID, req models.CreateDatabaseSourceRequest) (*models.DataSource, uuid.UUID, error) {
	if err := s.authorizeTenant(ctx, userID, tenantID); err != nil {
		return nil, uuid.Nil, err
	}

	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > consts.MaxNameLen {
		return nil, uuid.Nil, fmt.Errorf("%w: name must be 1-%d characters", errs.ErrValidation, consts.MaxNameLen)
	}

	if req.SyncIntervalSeconds != nil && *req.SyncIntervalSeconds < consts.MinSyncInterval {
		return nil, uuid.Nil, fmt.Errorf("%w: sync_interval_seconds must be at least %d", errs.ErrValidation, consts.MinSyncInterval)
	}

	if strings.TrimSpace(req.Credentials.Username) == "" ||
		req.Credentials.Password == "" {
		return nil, uuid.Nil, fmt.Errorf("%w: database username and password are required", errs.ErrValidation)
	}

	if len(req.Tables) == 0 {
		return nil, uuid.Nil, fmt.Errorf("%w: at least one table must be configured", errs.ErrValidation)
	}

	config := models.DatabaseSourceConfig{
		Engine:   "postgres",
		Host:     req.Host,
		Port:     req.Port,
		Database: req.Database,
		SSLMode:  req.SSLMode,
		Tables:   req.Tables,
	}

	if config.SSLMode == "" {
		config.SSLMode = "verify-full"
	}

	if err := database.ValidatePostgresConfig(config); err != nil {
		return nil, uuid.Nil, fmt.Errorf("%w: %v", errs.ErrValidation, err)
	}

	if err := validateDatabaseTables(config.Tables); err != nil {
		return nil, uuid.Nil, fmt.Errorf("%w: %v", errs.ErrValidation, err)
	}

	if s.encryptor == nil {
		return nil, uuid.Nil, errors.New("database credentials encryptor is not configured")
	}

	configJSON, err := json.Marshal(config)
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("marshal database configuration: %w", err)
	}

	credentialsJSON, err := json.Marshal(req.Credentials)
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("marshal database credentials: %w", err)
	}

	ciphertext, keyVersion, err := s.encryptor.Encrypt(credentialsJSON)

	clear(credentialsJSON)

	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("encrypt database credentials: %w", err)
	}

	src := &models.DataSource{
		ID:                  uuid.New(),
		TenantID:            tenantID,
		Type:                consts.SourceTypeDatabase,
		Name:                name,
		Config:              configJSON,
		SyncIntervalSeconds: req.SyncIntervalSeconds,
		CreatedBy:           userID,
	}

	runID, err := s.sourceMutator.CreateDatabaseSourceWithCredentials(ctx, src, ciphertext, keyVersion)
	if err != nil {
		return nil, uuid.Nil, err
	}

	savedSource, err := s.sourceReader.GetSource(ctx, tenantID, src.ID)
	if err != nil {
		return nil, runID, fmt.Errorf("database source was created but could not be retrieved: %w", err)
	}

	return savedSource, runID, nil
}

func validateDatabaseTables(tables []models.DatabaseTableConfig) error {
	seenTables := make(map[string]struct{}, len(tables))

	for _, table := range tables {
		if strings.TrimSpace(table.Schema) == "" || strings.TrimSpace(table.Table) == "" || strings.TrimSpace(table.Schema) != table.Schema || strings.TrimSpace(table.Table) != table.Table {
			return fmt.Errorf("invalid schema or table name")
		}

		tableKey := table.Schema + "." + table.Table
		if _, exists := seenTables[tableKey]; exists {
			return fmt.Errorf("duplicate table configuration: %s", tableKey)
		}
		seenTables[tableKey] = struct{}{}

		if len(table.SelectedColumns) == 0 {
			return fmt.Errorf("%s: selected_columns cannot be empty", tableKey)
		}

		if len(table.PrimaryKey) == 0 {
			return fmt.Errorf("%s: primary_key cannot be empty", tableKey)
		}

		selected := make(map[string]struct{}, len(table.SelectedColumns))

		for _, col := range table.SelectedColumns {
			if strings.TrimSpace(col) == "" || strings.TrimSpace(col) != col {
				return fmt.Errorf("%s: invalid selected column", tableKey)
			}
			if _, exists := selected[col]; exists {
				return fmt.Errorf("%s: duplicate selected column %q", tableKey, col)
			}
			selected[col] = struct{}{}
		}

		seenPK := make(map[string]struct{}, len(table.PrimaryKey))

		for _, pk := range table.PrimaryKey {
			if strings.TrimSpace(pk) == "" || strings.TrimSpace(pk) != pk {
				return fmt.Errorf("%s: invalid primary key column", tableKey)
			}
			if _, exists := seenPK[pk]; exists {
				return fmt.Errorf("%s: duplicate primary key column %q", tableKey, pk)
			}
			seenPK[pk] = struct{}{}

			if _, exists := selected[pk]; !exists {
				return fmt.Errorf("%s: primary key column %q must be included in selected_columns", tableKey, pk)
			}
		}
	}

	return nil
}
