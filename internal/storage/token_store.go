package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"
	"github.com/mtariq99/retrievion/internal/errs"
	"github.com/mtariq99/retrievion/models"
	"github.com/redis/go-redis/v9"
)

func tokenKey(tokenID string) string {
	return fmt.Sprintf("token:%s", tokenID)
}

func userTokensKey(userID uuid.UUID) string {
	return fmt.Sprintf("user:%s:tokens", userID)
}

// KEYS[1] = token key
// KEYS[2] = user token index
// KEYS[3] = user token generation key
// ARGV[1] = token ID
// ARGV[2] = serialized token JSON
// ARGV[3] = token TTL in milliseconds
// ARGV[4] = token generation
var saveUserTokenScript = redis.NewScript(`
local indexType = redis.call('TYPE', KEYS[2]).ok

if indexType ~= 'none' and indexType ~= 'set' then
    return redis.error_reply('user token index has unexpected type: ' .. indexType)
end

local currentGeneration = tonumber(redis.call('GET', KEYS[3]) or '0')
local tokenGeneration = tonumber(ARGV[4])

if currentGeneration ~= tokenGeneration then
    return redis.error_reply('stale user token generation')
end

redis.call('SADD', KEYS[2], ARGV[1])

local result = redis.pcall(
    'SET',
    KEYS[1],
    ARGV[2],
    'PX',
    ARGV[3]
)

if type(result) == 'table' and result.err then
    redis.call('SREM', KEYS[2], ARGV[1])
    return redis.error_reply(result.err)
end

local currentTTL = redis.call('PTTL', KEYS[2])
local requestedTTL = tonumber(ARGV[3])

if currentTTL < requestedTTL then
    redis.call('PEXPIRE', KEYS[2], requestedTTL)
end

return 1
`)

// KEYS[1] = token key
// Returns: 0 => missing/expired, 1 => revoked
var revokeTokenScript = redis.NewScript(`
local data = redis.call('GET', KEYS[1])
if not data then
    return 0
end

local ttl = redis.call('PTTL', KEYS[1])
if ttl <= 0 then
    return 0
end

local token = cjson.decode(data)
token.revoked = true

redis.call('SET', KEYS[1], cjson.encode(token), 'PX', ttl)

return 1
`)

func (r *RedisClient) SaveToken(ctx context.Context, token *models.OpaqueToken) error {
	if token == nil {
		return fmt.Errorf("save token: token is required")
	}

	ttl := time.Until(token.ExpiresAt)
	if ttl <= 0 {
		return fmt.Errorf("token already expired")
	}

	if token.IsService {
		if err := r.Store(ctx, tokenKey(token.TokenID), token, ttl); err != nil {
			return fmt.Errorf("save service token: %w", err)
		}
		return nil
	}

	data, err := json.Marshal(token)
	if err != nil {
		return fmt.Errorf("save token: marshal: %w", err)
	}

	ttlMillis := ttl.Milliseconds()
	if ttlMillis < 1 {
		ttlMillis = 1
	}

	if err := saveUserTokenScript.Run(
		ctx,
		r.client,
		[]string{
			tokenKey(token.TokenID),
			userTokensKey(token.UserID),
			userTokenGenerationKey(token.UserID),
		},
		token.TokenID,
		data,
		ttlMillis,
		token.TokenGeneration,
	).Err(); err != nil {
		return fmt.Errorf("save user token atomically: %w", err)
	}

	return nil
}

func (r *RedisClient) GetToken(ctx context.Context, tokenID string) (*models.OpaqueToken, error) {
	raw, err := r.Load(ctx, tokenKey(tokenID))
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, errs.ErrTokenNotFound
		}
		return nil, err
	}

	if raw == nil {
		return nil, errs.ErrTokenNotFound
	}

	var token models.OpaqueToken
	if err := json.Unmarshal(raw, &token); err != nil {
		return nil, fmt.Errorf("redis GetToken unmarshal: %w", err)
	}

	return &token, nil
}

func (r *RedisClient) RevokeToken(ctx context.Context, tokenID string) error {
	result, err := revokeTokenScript.Run(ctx, r.client, []string{tokenKey(tokenID)}).Int64()
	if err != nil {
		return fmt.Errorf("redis RevokeToken: %w", err)
	}

	if result == 0 {
		return redis.Nil
	}

	return nil
}

func (r *RedisClient) RevokeAllUserTokens(ctx context.Context, userID uuid.UUID) error {
	if _, err := r.IncrementUserTokenGeneration(ctx, userID); err != nil {
		return fmt.Errorf("redis RevokeAllUserTokens: advance token generation: %w", err)
	}
	indexKey := userTokensKey(userID)

	tokenIDs, err := r.client.SMembers(ctx, indexKey).Result()
	if err != nil {
		return fmt.Errorf("redis RevokeAllUserTokens: list token IDs: %w", err)
	}

	var revokeErrors []error

	for _, id := range tokenIDs {
		err := r.RevokeToken(ctx, id)

		if errors.Is(err, redis.Nil) {
			if cleanupErr := r.client.SRem(ctx, indexKey, id).Err(); cleanupErr != nil {
				revokeErrors = append(revokeErrors, fmt.Errorf("remove stale token index entry %s: %w", id, cleanupErr))
			}
			continue
		}

		if err != nil {
			revokeErrors = append(revokeErrors, fmt.Errorf("revoke token %s: %w", id, err))
			continue
		}

		if cleanupErr := r.client.SRem(ctx, indexKey, id).Err(); cleanupErr != nil {
			revokeErrors = append(
				revokeErrors,
				fmt.Errorf("remove revoked token index entry %s: %w", id, cleanupErr),
			)
		}
	}

	if err := errors.Join(revokeErrors...); err != nil {
		return fmt.Errorf("redis RevokeAllUserTokens: %w", err)
	}

	return nil
}

func (r *RedisClient) DeleteToken(ctx context.Context, tokenID string) error {
	return r.Delete(ctx, tokenKey(tokenID))
}

func consumedKey(tokenID string) string {
	return fmt.Sprintf("token_consumed:%s", tokenID)
}

// KEYS[1] = token key
// KEYS[2] = consumed marker
// KEYS[3] = user token generation key
//
// ARGV[1] = consumed timestamp (Unix milliseconds)
// ARGV[2] = expected user ID
//
// Returns:
//  0 = missing or expired
// -1 = already consumed
// -2 = invalid, revoked, wrong type, or stale generation
//  string = consumed token JSON

var consumeTokenScript = redis.NewScript(`
local data = redis.call('GET', KEYS[1])
if not data then
    return 0
end

local ttl = redis.call('PTTL', KEYS[1])
if ttl <= 0 then
    return 0
end

local ok, token = pcall(cjson.decode, data)
if not ok or type(token) ~= 'table' then
    return -2
end

if token.revoked == true then
    return -2
end

if token.is_service == true then
    return -2
end

if token.token_type ~= 'refresh' then
    return -2
end

if token.user_id ~= ARGV[2] then
    return -2
end

local currentGeneration = tonumber(redis.call('GET', KEYS[3]) or '0')
local tokenGeneration = tonumber(token.token_generation)

if not tokenGeneration or tokenGeneration ~= currentGeneration then
    return -2
end

local consumed = redis.call(
    'SET',
    KEYS[2],
    ARGV[1],
    'NX',
    'PX',
    ttl
)

if not consumed then
    return -1
end

return data
`)

func (r *RedisClient) ConsumeToken(ctx context.Context, tokenID string, userID uuid.UUID) (*models.OpaqueToken, error) {
	res, err := consumeTokenScript.Run(
		ctx,
		r.client,
		[]string{
			tokenKey(tokenID),
			consumedKey(tokenID),
			userTokenGenerationKey(userID),
		},
		time.Now().UnixMilli(),
		userID.String(),
	).Result()
	if err != nil {
		return nil, wrapRedisUnavailable("redis ConsumeToken", err)
	}

	switch v := res.(type) {
	case int64:
		switch v {
		case -1:
			return nil, errs.ErrTokenAlreadyConsumed
		case -2:
			return nil, errs.ErrTokenNotFound
		default:
			return nil, errs.ErrTokenNotFound
		}

	case string:
		var token models.OpaqueToken
		if err := json.Unmarshal([]byte(v), &token); err != nil {
			return nil, fmt.Errorf("redis ConsumeToken unmarshal: %w", err)
		}
		return &token, nil

	default:
		return nil, fmt.Errorf("redis ConsumeToken: unexpected result type %T", res)
	}
}

// ReleaseToken removes the consumed marker (rollback when rotation fails).
func (r *RedisClient) ReleaseToken(ctx context.Context, tokenID string) error {
	return r.Delete(ctx, consumedKey(tokenID))
}

// ConsumedAt returns when the token was consumed, if it was.
func (r *RedisClient) ConsumedAt(ctx context.Context, tokenID string) (time.Time, bool, error) {
	ms, err := r.client.Get(ctx, consumedKey(tokenID)).Int64()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, wrapRedisUnavailable("redis ConsumedAt", err)
	}
	return time.UnixMilli(ms), true, nil
}

func userTokenGenerationKey(userID uuid.UUID) string {
	return fmt.Sprintf("user:%s:token_generation", userID)
}

func (r *RedisClient) GetUserTokenGeneration(ctx context.Context, userID uuid.UUID) (int64, error) {
	generation, err := r.client.Get(ctx, userTokenGenerationKey(userID)).Int64()

	if err == redis.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, wrapRedisUnavailable("get user token generation", err)
	}

	return generation, nil
}

func (r *RedisClient) IncrementUserTokenGeneration(ctx context.Context, userID uuid.UUID) (int64, error) {
	generation, err := r.client.Incr(ctx, userTokenGenerationKey(userID)).Result()
	if err != nil {
		return 0, wrapRedisUnavailable("increment user token generation", err)
	}

	return generation, nil
}
