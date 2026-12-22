package redis

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/valkey-io/valkey-go"
)

const setAndDeleteScript = `redis.call('SET', KEYS[1], ARGV[1], unpack(ARGV, 2))
for i = 2, #KEYS do redis.call('DEL', KEYS[i]) end
return 1`

const setManyScript = `for i = 1, #KEYS do redis.call('SET', KEYS[i], ARGV[i], unpack(ARGV, #KEYS + 1)) end
return 1`

const hashSetScript = `for i = 2, #ARGV, 2 do redis.call('HSET', KEYS[1], ARGV[i], ARGV[i + 1]) end
redis.call('PEXPIRE', KEYS[1], ARGV[1])
return 1`

func (c *Client) SetIfExists(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	set := c.underlying.B().Set().Key(key).Value(value).Xx()
	var cmd valkey.Completed
	switch {
	case ttl == KeepTTL:
		cmd = set.Keepttl().Build()
	case ttl <= 0:
		cmd = set.Build()
	case ttl%time.Second == 0:
		cmd = set.ExSeconds(int64(ttl / time.Second)).Build()
	default:
		cmd = set.PxMilliseconds(milliseconds(ttl)).Build()
	}
	err := c.do(ctx, cmd).Error()
	if valkey.IsValkeyNil(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *Client) SetAndDelete(ctx context.Context, key, value string, ttl time.Duration, del ...string) error {
	stale := slices.DeleteFunc(slices.Clone(del), func(other string) bool { return other == key })
	if len(stale) == 0 {
		return c.Set(ctx, key, value, ttl)
	}
	args := append([]string{value}, expiryArgs(ttl)...)
	return c.eval(ctx, setAndDeleteScript, append([]string{key}, stale...), args...).Error()
}

func (c *Client) SetMany(ctx context.Context, values map[string]string, ttl time.Duration) error {
	if len(values) == 0 {
		return nil
	}
	expiry := expiryArgs(ttl)
	if len(expiry) == 0 {
		pairs := c.underlying.B().Mset().KeyValue()
		for key, value := range values {
			pairs = pairs.KeyValue(key, value)
		}
		return c.do(ctx, pairs.Build()).Error()
	}
	keys := make([]string, 0, len(values))
	args := make([]string, 0, len(values)+len(expiry))
	for key, value := range values {
		keys = append(keys, key)
		args = append(args, value)
	}
	return c.eval(ctx, setManyScript, keys, append(args, expiry...)...).Error()
}

func (c *Client) HSetWithTTL(ctx context.Context, key string, fields map[string]string, ttl time.Duration) error {
	if len(fields) == 0 {
		return errors.New("platform/cache/redis: no fields to set")
	}
	if err := positive("ttl", ttl); err != nil {
		return err
	}
	args := make([]string, 1, 1+2*len(fields))
	args[0] = strconv.FormatInt(milliseconds(ttl), 10)
	for field, value := range fields {
		args = append(args, field, value)
	}
	return c.eval(ctx, hashSetScript, []string{key}, args...).Error()
}

func expiryArgs(ttl time.Duration) []string {
	switch {
	case ttl == KeepTTL:
		return []string{"KEEPTTL"}
	case ttl <= 0:
		return nil
	}
	return []string{"PX", strconv.FormatInt(milliseconds(ttl), 10)}
}
