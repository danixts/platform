package redis

import (
	"context"
	"strconv"
	"time"

	"github.com/valkey-io/valkey-go"
)

const listPushScript = `for i = 2, #ARGV do redis.call('RPUSH', KEYS[1], ARGV[i]) end
redis.call('PEXPIRE', KEYS[1], ARGV[1])
return 1`

func (c *Client) ListPush(ctx context.Context, key string, ttl time.Duration, values ...string) error {
	if len(values) == 0 {
		return nil
	}
	if err := positive("ttl", ttl); err != nil {
		return err
	}
	args := append([]string{strconv.FormatInt(milliseconds(ttl), 10)}, values...)
	return c.eval(ctx, listPushScript, []string{key}, args...).Error()
}

func (c *Client) ListRemove(ctx context.Context, key, value string) (int64, error) {
	return c.do(ctx, c.underlying.B().Lrem().Key(key).Count(0).Element(value).Build()).AsInt64()
}

func (c *Client) ListPop(ctx context.Context, key string, max int) ([]string, error) {
	if max <= 0 {
		return []string{}, nil
	}
	popped, err := c.do(ctx, c.underlying.B().Lpop().Key(key).Count(int64(max)).Build()).AsStrSlice()
	if valkey.IsValkeyNil(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return popped, nil
}
