package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/enums"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
)

type testOpaqueStore struct {
	tokens        map[string]*models.OpaqueToken
	mu            sync.Mutex
	consumed      map[string]time.Time
	generations   map[uuid.UUID]int64
	consumedAtErr error
	getTokenErr   error
	revokeAllErr  error
}

func newTestOpaqueStore() *testOpaqueStore {
	return &testOpaqueStore{tokens: make(map[string]*models.OpaqueToken), generations: make(map[uuid.UUID]int64)}
}

func (s *testOpaqueStore) SaveToken(_ context.Context, token *models.OpaqueToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if token == nil {
		return errors.New("token is required")
	}

	if !token.IsService && token.TokenGeneration != s.generations[token.UserID] {
		return errors.New("stale user token generation")
	}

	copied := *token
	s.tokens[token.TokenID] = &copied
	return nil
}

func (s *testOpaqueStore) GetToken(_ context.Context, id string) (*models.OpaqueToken, error) {
	if s.getTokenErr != nil {
		return nil, s.getTokenErr
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	token, ok := s.tokens[id]
	if !ok {
		return nil, errors.New("token not found")
	}

	copied := *token
	return &copied, nil
}

func (s *testOpaqueStore) RevokeToken(_ context.Context, id string) error {
	token, ok := s.tokens[id]
	if !ok {
		return errors.New("token not found")
	}
	token.Revoked = true
	return nil
}

func (s *testOpaqueStore) RevokeAllUserTokens(_ context.Context, userID uuid.UUID) error {
	if s.revokeAllErr != nil {
		return s.revokeAllErr
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.generations[userID]++

	for _, token := range s.tokens {
		if token.UserID == userID {
			token.Revoked = true
		}
	}

	return nil
}

type testTenantMembershipReader struct {
	membership *models.TenantMember
	err        error
	calls      int
}

func (r *testTenantMembershipReader) GetMembership(
	_ context.Context,
	tenantID, userID uuid.UUID,
) (*models.TenantMember, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return r.membership, nil
}

func newTestOpaqueService(
	store *testOpaqueStore,
	membership *testTenantMembershipReader,
) *OpaqueTokenService {
	return NewOpaqueTokenService(store, NewTokenConfig(), membership)
}

func TestIntrospectToken_PreservesServiceIdentity(t *testing.T) {
	store := newTestOpaqueStore()
	store.tokens["stok_test"] = &models.OpaqueToken{
		TokenID:   "stok_test",
		TokenType: "service",
		IsService: true,
		ClientID:  "client-123",
		TenantID:  uuid.New(),
		ExpiresAt: time.Now().Add(time.Minute),
	}

	service := newTestOpaqueService(store, &testTenantMembershipReader{})
	got, err := service.IntrospectToken(context.Background(), "stok_test")
	if err != nil {
		t.Fatal(err)
	}

	if !got.Active || !got.IsService || got.ClientID != "client-123" {
		t.Fatalf("service identity not preserved: %+v", got)
	}
}

func TestValidateUserTenantMembership(t *testing.T) {
	tenantID, userID := uuid.New(), uuid.New()

	tests := []struct {
		name     string
		reader   *testTenantMembershipReader
		tenantID uuid.UUID
		userID   uuid.UUID
		wantErr  bool
	}{
		{
			name: "valid membership",
			reader: &testTenantMembershipReader{
				membership: &models.TenantMember{
					TenantID: tenantID,
					UserID:   userID,
				},
			},
			tenantID: tenantID,
			userID:   userID,
		},
		{
			name: "membership removed",
			reader: &testTenantMembershipReader{
				err: errs.ErrNotFound,
			},
			tenantID: tenantID,
			userID:   userID,
			wantErr:  true,
		},
		{
			name: "membership lookup failure",
			reader: &testTenantMembershipReader{
				err: errors.New("database unavailable"),
			},
			tenantID: tenantID,
			userID:   userID,
			wantErr:  true,
		},
		{
			name: "mismatched membership identity",
			reader: &testTenantMembershipReader{
				membership: &models.TenantMember{
					TenantID: uuid.New(),
					UserID:   userID,
				},
			},
			tenantID: tenantID,
			userID:   userID,
			wantErr:  true,
		},
		{
			name:     "missing tenant ID",
			reader:   &testTenantMembershipReader{},
			tenantID: uuid.Nil,
			userID:   userID,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := newTestOpaqueService(
				newTestOpaqueStore(),
				tt.reader,
			)

			err := service.ValidateUserTenantMembership(
				context.Background(),
				tt.tenantID,
				tt.userID,
			)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRefreshAccessToken_RejectsRemovedMembership(t *testing.T) {
	store := newTestOpaqueStore()
	tenantID, userID := uuid.New(), uuid.New()

	store.tokens["rtok_test"] = &models.OpaqueToken{
		TokenID:   "rtok_test",
		UserID:    userID,
		TenantID:  tenantID,
		UserRole:  string(enums.RoleUser),
		TokenType: "refresh",
		ExpiresAt: time.Now().Add(time.Hour),
	}

	reader := &testTenantMembershipReader{err: errs.ErrNotFound}
	service := newTestOpaqueService(store, reader)

	_, err := service.RefreshAccessToken(
		context.Background(),
		"rtok_test",
		"127.0.0.1",
		"test-agent",
	)
	if err == nil {
		t.Fatal("expected refresh to fail after membership removal")
	}

	if _, exists := store.tokens["rtok_test"]; !exists {
		t.Fatal("original refresh token should remain stored")
	}

	if len(store.tokens) != 1 {
		t.Fatalf("expected no new tokens, got %d stored tokens", len(store.tokens))
	}
}

func TestRefreshAccessToken_RejectsServiceToken(t *testing.T) {
	store := newTestOpaqueStore()
	store.tokens["stok_test"] = &models.OpaqueToken{
		TokenID:   "stok_test",
		TokenType: "refresh",
		IsService: true,
		ClientID:  "client-123",
		TenantID:  uuid.New(),
		ExpiresAt: time.Now().Add(time.Hour),
	}

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	_, err := service.RefreshAccessToken(
		context.Background(),
		"stok_test",
		"",
		"",
	)
	if err == nil {
		t.Fatal("expected service token to be rejected by user refresh flow")
	}
}

// add a consumed map to each stub struct and initialise it in its constructor
//   consumed map[string]bool

func (s *testOpaqueStore) ConsumeToken(ctx context.Context, tokenID string, userID uuid.UUID) (*models.OpaqueToken, error) {
	s.mu.Lock() // drop the locking if your stub doesn't have a mutex
	defer s.mu.Unlock()

	tok, ok := s.tokens[tokenID]
	if !ok || time.Now().After(tok.ExpiresAt) {
		return nil, errs.ErrTokenNotFound
	}
	if s.consumed == nil {
		s.consumed = make(map[string]time.Time)
	}
	// ...
	if _, done := s.consumed[tokenID]; done {
		return nil, errs.ErrTokenAlreadyConsumed
	}
	s.consumed[tokenID] = time.Now()

	cp := *tok // return a copy, like the Redis version does
	return &cp, nil
}

func (s *testOpaqueStore) ReleaseToken(ctx context.Context, tokenID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.consumed, tokenID)
	return nil
}

func (s *testOpaqueStore) ConsumedAt(_ context.Context, tokenID string) (time.Time, bool, error) {
	if s.consumedAtErr != nil {
		return time.Time{}, false, s.consumedAtErr
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	at, ok := s.consumed[tokenID]
	return at, ok, nil
}

func (s *testOpaqueStore) GetUserTokenGeneration(_ context.Context, userID uuid.UUID) (int64, error) {
	return s.generations[userID], nil
}

func (s *testOpaqueStore) IncrementUserTokenGeneration(_ context.Context, userID uuid.UUID) (int64, error) {
	s.generations[userID]++
	return s.generations[userID], nil
}

func TestRefreshAccessToken_RejectsTokenAfterLogout(t *testing.T) {
	store := newTestOpaqueStore()

	userID := uuid.New()
	tenantID := uuid.New()

	store.tokens["rtok_test"] = &models.OpaqueToken{
		TokenID:         "rtok_test",
		UserID:          userID,
		TenantID:        tenantID,
		UserRole:        string(enums.RoleUser),
		TokenType:       "refresh",
		TokenGeneration: 0,
		ExpiresAt:       time.Now().Add(time.Hour),
	}

	membership := &testTenantMembershipReader{
		membership: &models.TenantMember{
			UserID:   userID,
			TenantID: tenantID,
		},
	}

	service := newTestOpaqueService(store, membership)

	// Simulate logout before the refresh operation.
	if err := service.RevokeAllUserTokens(context.Background(), userID); err != nil {
		t.Fatal(err)
	}

	_, err := service.RefreshAccessToken(
		context.Background(),
		"rtok_test",
		"127.0.0.1",
		"test-agent",
	)

	if err == nil {
		t.Fatal("expected refresh to fail after logout")
	}

	if len(store.tokens) != 1 {
		t.Fatalf("expected no replacement tokens, got %d", len(store.tokens))
	}
}

func TestGenerateTokenPairAtGeneration_RejectsStaleGeneration(t *testing.T) {
	store := newTestOpaqueStore()

	userID := uuid.New()
	tenantID := uuid.New()

	user := &models.User{
		ID:   userID,
		Name: "Test User",
	}

	// Simulate logout advancing the generation.
	store.generations[userID] = 1

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	_, err := service.generateTokenPairAtGeneration(
		context.Background(),
		user,
		tenantID,
		"127.0.0.1",
		"test-agent",
		0,
	)

	if err == nil {
		t.Fatal("expected stale generation to be rejected")
	}

	if len(store.tokens) != 0 {
		t.Fatalf("expected no tokens to be created, got %d", len(store.tokens))
	}
}

func TestClassifyReplay(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name       string
		consumedAt time.Time
		want       consts.ReplayVerdict
	}{
		{
			name:       "recent replay",
			consumedAt: now.Add(-5 * time.Second),
			want:       consts.ReplayRetry,
		},
		{
			name:       "exact grace boundary",
			consumedAt: now.Add(-consts.RefreshReuseGrace),
			want:       consts.ReplayRetry,
		},
		{
			name:       "outside grace period",
			consumedAt: now.Add(-11 * time.Second),
			want:       consts.ReplayTheft,
		},
		{
			name:       "future timestamp",
			consumedAt: now.Add(time.Second),
			want:       consts.ReplayTheft,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyReplay(tt.consumedAt, now, consts.RefreshReuseGrace)
			if got != tt.want {
				t.Fatalf("classifyReplay() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandleReplay_RecentReplay(t *testing.T) {
	store := newTestOpaqueStore()
	store.consumed = map[string]time.Time{
		"rtok_test": time.Now().Add(-time.Second),
	}

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	err := service.handleReplay(context.Background(), "rtok_test")
	if !errors.Is(err, errs.ErrInvalidToken) {
		t.Fatalf("expected invalid token error, got %v", err)
	}
}

func TestHandleReplay_OldReplayRevokesUserTokens(t *testing.T) {
	store := newTestOpaqueStore()
	userID := uuid.New()

	store.tokens["rtok_test"] = &models.OpaqueToken{
		TokenID: "rtok_test",
		UserID:  userID,
		Revoked: false,
	}

	store.consumed = map[string]time.Time{
		"rtok_test": time.Now().Add(-11 * time.Second),
	}

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	err := service.handleReplay(context.Background(), "rtok_test")
	if !errors.Is(err, errs.ErrRefreshReuseDetected) {
		t.Fatalf("expected ErrRefreshReuseDetected, got %v", err)
	}

	if !store.tokens["rtok_test"].Revoked {
		t.Fatal("expected refresh token to be revoked")
	}

	if store.generations[userID] != 1 {
		t.Fatalf("expected generation 1, got %d", store.generations[userID])
	}
}

func TestHandleReplay_PreservesConsumedAtError(t *testing.T) {
	store := newTestOpaqueStore()
	expectedErr := errors.New("redis unavailable")
	store.consumedAtErr = expectedErr

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	err := service.handleReplay(context.Background(), "rtok_test")
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected underlying Redis error, got %v", err)
	}
}

func TestHandleReplay_PreservesGetTokenError(t *testing.T) {
	store := newTestOpaqueStore()
	expectedErr := errors.New("redis unavailable")
	store.getTokenErr = expectedErr
	store.consumed = map[string]time.Time{
		"rtok_test": time.Now().Add(-11 * time.Second),
	}

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	err := service.handleReplay(context.Background(), "rtok_test")
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected underlying Redis error, got %v", err)
	}
}

func TestHandleReplay_PreservesRevocationError(t *testing.T) {
	store := newTestOpaqueStore()
	userID := uuid.New()
	expectedErr := errors.New("redis unavailable")

	store.tokens["rtok_test"] = &models.OpaqueToken{
		TokenID: "rtok_test",
		UserID:  userID,
	}
	store.consumed = map[string]time.Time{
		"rtok_test": time.Now().Add(-11 * time.Second),
	}
	store.revokeAllErr = expectedErr

	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	err := service.handleReplay(context.Background(), "rtok_test")
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected underlying Redis error, got %v", err)
	}
}

func TestHandleReplay_MissingConsumedMarker(t *testing.T) {
	store := newTestOpaqueStore()
	service := newTestOpaqueService(store, &testTenantMembershipReader{})

	err := service.handleReplay(context.Background(), "rtok_test")
	if !errors.Is(err, errs.ErrInvalidToken) {
		t.Fatalf("expected invalid token error, got %v", err)
	}
}
