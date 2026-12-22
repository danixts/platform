package redis

import (
	"context"
	"crypto/rand"
	"fmt"
	"strconv"
	"time"
)

const counterScript = `redis.call('INCRBY', KEYS[1], ARGV[1])
if ARGV[3] == '1' or redis.call('PTTL', KEYS[1]) < 0 then redis.call('PEXPIRE', KEYS[1], ARGV[2]) end
return redis.call('GET', KEYS[1])`

const slidingWindowScript = `local clock = redis.call('TIME')
local now = clock[1] * 1000000 + clock[2]
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', string.format('%.0f', now - ARGV[1]))
redis.call('ZADD', KEYS[1], string.format('%.0f', now), ARGV[2])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return redis.call('ZCARD', KEYS[1])`

func (c *Client) IncrBy(ctx context.Context, key string, delta int64) (int64, error) {
	return c.do(ctx, c.underlying.B().Incrby().Key(key).Increment(delta).Build()).AsInt64()
}

func (c *Client) IncrWithTTL(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	return c.incrExpiring(ctx, key, delta, ttl, "0")
}

func (c *Client) IncrRefreshTTL(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	return c.incrExpiring(ctx, key, delta, ttl, "1")
}

func (c *Client) incrExpiring(ctx context.Context, key string, delta int64, ttl time.Duration, refresh string) (int64, error) {
	if err := positive("ttl", ttl); err != nil {
		return 0, err
	}
	return c.eval(ctx, counterScript, []string{key},
		strconv.FormatInt(delta, 10), strconv.FormatInt(milliseconds(ttl), 10), refresh).AsInt64()
}

func (c *Client) SlidingWindowAdd(ctx context.Context, key string, window time.Duration) (count int64, err error) {
	if err := positive("window", window); err != nil {
		return 0, err
	}
	return c.eval(ctx, slidingWindowScript, []string{key},
		strconv.FormatInt(window.Microseconds(), 10), rand.Text(), strconv.FormatInt(milliseconds(window), 10)).AsInt64()
}

func positive(name string, duration time.Duration) error {
	if duration <= 0 {
		return fmt.Errorf("platform/cache/redis: %s must be positive, got %v", name, duration)
	}
	return nil
}
