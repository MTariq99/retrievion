package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

var rateLimitScript = redis.NewScript(
	`
local count = redis.call("INCR",KEYS[1])
	if count == 1 then
	redis.call("PEXPIRE",KEYS[1],ARGV[1])
	end
	local ttl = redis.call("PTTL", KEYS[1])

return {count, ttl}
	`,
)

func (r *RedisClient) AllowRateLimit(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error) {
	if key == "" {
		return false, 0, fmt.Errorf("rate limit key is required")
	}
	if limit <= 0 {
		return false, 0, fmt.Errorf("rate limit must be positive")
	}
	if window <= 0 {
		return false, 0, fmt.Errorf("rate limit window must be positive")
	}
	result, err := rateLimitScript.Run(ctx, r.client, []string{key}, window.Milliseconds()).Int64Slice()
	if err != nil {
		return false, 0, fmt.Errorf("execute rate limit script: %w", err)
	}
	if len(result) != 2 {
		return false, 0, fmt.Errorf("unexpected rate limit script result")
	}
	count := result[0]
	ttl := time.Duration(result[1]) * time.Millisecond

	if count <= int64(limit) {
		return true, ttl, nil
	}

	if ttl <= 0 {
		ttl = window
	}

	return false, ttl, nil
}
