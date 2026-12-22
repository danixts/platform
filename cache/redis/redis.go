package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	defaultPingTimeout = 3 * time.Second
	commandTimeout     = 3 * time.Second
	maxReadRetries     = 3
	minRetryBackoff    = 8 * time.Millisecond
	// 1<<2 connections. The library default follows GOMAXPROCS, which leaves CPU limited pods with fewer.
	pipelineMultiplex = 2
)

// KeepTTL makes Set overwrite a value without touching its expiration.
const KeepTTL time.Duration = -1

// NoExpiry is what TTL reports for a key that never expires.
const NoExpiry time.Duration = -1

const compareAndDeleteScript = `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0`

type Config struct {
	URL         string
	PingTimeout time.Duration
}

type Client struct {
	underlying valkey.Client
	lifetime   context.Context
	shutdown   context.CancelFunc
	outage     outage
}

func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("platform/cache/redis: empty URL")
	}
	if cfg.PingTimeout == 0 {
		cfg.PingTimeout = defaultPingTimeout
	}
	opts, err := clientOptions(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), cfg.PingTimeout)
	defer cancel()
	underlying, err := connect(pingCtx, opts)
	for retry := new(outage); unavailable(pingCtx, err) && retry.wait(pingCtx); {
		underlying, err = connect(pingCtx, opts)
	}
	if err != nil {
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	lifetime, shutdown := context.WithCancel(context.Background())
	client := &Client{underlying: underlying, lifetime: lifetime, shutdown: shutdown}

	if err := client.Ping(pingCtx); err != nil {
		shutdown()
		go underlying.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return client, nil
}

// The library dials without a context, so a late client is closed once it arrives.
func connect(ctx context.Context, opts valkey.ClientOption) (valkey.Client, error) {
	type attempt struct {
		client valkey.Client
		err    error
	}
	result := make(chan attempt, 1)
	go func() {
		client, err := valkey.NewClient(opts)
		if err != nil && client != nil {
			client.Close()
			client = nil
		}
		result <- attempt{client, err}
	}()

	select {
	case dialed := <-result:
		return dialed.client, dialed.err
	case <-ctx.Done():
		go func() {
			if dialed := <-result; dialed.client != nil {
				dialed.client.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// AlwaysPipelining keeps a reader on every connection, so one caller's deadline
// cannot tear down a shared socket and a dropped idle one is noticed at once.
func clientOptions(url string) (valkey.ClientOption, error) {
	opts, err := valkey.ParseURL(url)
	if err != nil {
		return valkey.ClientOption{}, err
	}
	opts.DisableCache = true
	opts.ForceSingleClient = true
	opts.AlwaysPipelining = true
	opts.PipelineMultiplex = pipelineMultiplex
	opts.RetryDelay = retryDelay
	opts.DialCtxFn = dialGreeted(opts.DialCtxFn)
	if opts.ConnWriteTimeout == 0 {
		opts.ConnWriteTimeout = commandTimeout
	}
	if opts.Dialer.Timeout == 0 {
		opts.Dialer.Timeout = commandTimeout
	}
	return opts, nil
}

// The library retries reads without limit when the context has no deadline.
func retryDelay(attempts int, _ valkey.Completed, _ error) time.Duration {
	if attempts > maxReadRetries {
		return -1
	}
	return minRetryBackoff << (attempts - 1)
}

// A command that may have reached the server is never repeated unless it only
// reads: a second SetNX, Incr, Publish or Eval could run twice. One that surely
// did not run is repeated while the outage is short.
func (c *Client) do(ctx context.Context, cmd valkey.Completed) valkey.ValkeyResult {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd = cmd.Pin()
	for {
		reply := c.attempt(ctx, cmd)
		if !neverRan(ctx, cmd, reply.Error()) {
			if errors.Is(reply.NonValkeyError(), valkey.ErrClosing) {
				return valkey.NewErrorResult(ErrClosed)
			}
			if reply.NonValkeyError() == nil {
				c.outage.over()
			}
			return reply
		}
		if c.lifetime.Err() != nil {
			return valkey.NewErrorResult(ErrClosed)
		}
		if !c.outage.wait(ctx) {
			if ctx.Err() != nil {
				return valkey.NewErrorResult(fmt.Errorf("%w: %w", ctx.Err(), reply.Error()))
			}
			return reply
		}
	}
}

// The library ignores ctx while its queue is full or a connection is being
// opened, so the call runs apart and the caller leaves at its deadline.
func (c *Client) attempt(ctx context.Context, cmd valkey.Completed) valkey.ValkeyResult {
	result := make(chan valkey.ValkeyResult, 1)
	go func() { result <- c.underlying.Do(ctx, cmd) }()

	select {
	case reply := <-result:
		return reply
	case <-ctx.Done():
	}
	select {
	case reply := <-result:
		return reply
	default:
		return valkey.NewErrorResult(ctx.Err())
	}
}

func (c *Client) Close() error {
	if c == nil || c.underlying == nil {
		return nil
	}
	c.shutdown()
	c.underlying.Close()
	return nil
}

func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, c.underlying.B().Ping().Build()).Error()
}

func (c *Client) Get(ctx context.Context, key string) (value string, found bool, err error) {
	stored, err := c.do(ctx, c.underlying.B().Get().Key(key).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return stored, true, nil
}

// Lookup is the answer for one key of MGet.
type Lookup struct {
	Value string
	Found bool
}

// MGet reads several keys in one round trip and answers in the order of keys.
// A key that does not hold a string is reported as not found.
func (c *Client) MGet(ctx context.Context, keys ...string) ([]Lookup, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	replies, err := c.do(ctx, c.underlying.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return nil, err
	}
	lookups := make([]Lookup, len(replies))
	for i := range replies {
		value, err := replies[i].ToString()
		if valkey.IsValkeyNil(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		lookups[i] = Lookup{Value: value, Found: true}
	}
	return lookups, nil
}

func (c *Client) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	set := c.underlying.B().Set().Key(key).Value(value)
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
	return c.do(ctx, cmd).Error()
}

// SetNX stores value only when key is absent and reports whether it did. An
// error leaves the outcome unknown: the write may have reached the server, or
// may still reach it after the call returned.
func (c *Client) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	set := c.underlying.B().Set().Key(key).Value(value).Nx()
	var cmd valkey.Completed
	switch {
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

// CompareAndDelete removes key only while it still holds value, which releases
// a lock without stealing the one another owner took after it expired.
func (c *Client) CompareAndDelete(ctx context.Context, key, value string) (bool, error) {
	deleted, err := c.Eval(ctx, compareAndDeleteScript, []string{key}, value)
	if err != nil {
		return false, err
	}
	return deleted == 1, nil
}

// Eval runs a Lua script that returns an integer.
func (c *Client) Eval(ctx context.Context, script string, keys []string, args ...string) (int64, error) {
	cmd := c.underlying.B().Eval().Script(script).Numkeys(int64(len(keys))).Key(keys...).Arg(args...).Build()
	return c.do(ctx, cmd).AsInt64()
}

func (c *Client) Incr(ctx context.Context, key string) (int64, error) {
	return c.do(ctx, c.underlying.B().Incr().Key(key).Build()).AsInt64()
}

func (c *Client) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	return c.do(ctx, c.underlying.B().Del().Key(keys...).Build()).Error()
}

func (c *Client) Exists(ctx context.Context, key string) (bool, error) {
	count, err := c.do(ctx, c.underlying.B().Exists().Key(key).Build()).AsInt64()
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (c *Client) Expire(ctx context.Context, key string, ttl time.Duration) error {
	expire := c.underlying.B()
	var cmd valkey.Completed
	if ttl%time.Second == 0 {
		cmd = expire.Expire().Key(key).Seconds(int64(ttl / time.Second)).Build()
	} else {
		cmd = expire.Pexpire().Key(key).Milliseconds(milliseconds(ttl)).Build()
	}
	return c.do(ctx, cmd).Error()
}

// TTL reports the remaining life of key: found is false when the key does not
// exist and ttl is NoExpiry when it never expires.
func (c *Client) TTL(ctx context.Context, key string) (ttl time.Duration, found bool, err error) {
	millis, err := c.do(ctx, c.underlying.B().Pttl().Key(key).Build()).AsInt64()
	switch {
	case err != nil:
		return 0, false, err
	case millis == -2:
		return 0, false, nil
	case millis < 0:
		return NoExpiry, true, nil
	}
	return time.Duration(millis) * time.Millisecond, true, nil
}

// Scan returns every key matching pattern, without repetitions. count is the
// per round trip hint and is ignored when not positive.
func (c *Client) Scan(ctx context.Context, pattern string, count int64) ([]string, error) {
	var (
		keys   []string
		cursor uint64
		seen   = make(map[string]struct{})
	)
	for {
		scan := c.underlying.B().Scan().Cursor(cursor).Match(pattern)
		var cmd valkey.Completed
		if count > 0 {
			cmd = scan.Count(count).Build()
		} else {
			cmd = scan.Build()
		}
		page, err := c.do(ctx, cmd).AsScanEntry()
		if err != nil {
			return nil, err
		}
		for _, key := range page.Elements {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		if cursor = page.Cursor; cursor == 0 {
			return keys, nil
		}
	}
}

func (c *Client) HIncrBy(ctx context.Context, key, field string, delta int64) (int64, error) {
	cmd := c.underlying.B().Hincrby().Key(key).Field(field).Increment(delta).Build()
	return c.do(ctx, cmd).AsInt64()
}

func (c *Client) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	return c.do(ctx, c.underlying.B().Hgetall().Key(key).Build()).AsStrMap()
}

// Rename moves key to newKey and reports false when key does not exist.
func (c *Client) Rename(ctx context.Context, key, newKey string) (bool, error) {
	err := c.do(ctx, c.underlying.B().Rename().Key(key).Newkey(newKey).Build()).Error()
	if reply, ok := valkey.IsValkeyErr(err); ok && strings.Contains(strings.ToLower(reply.Error()), "no such key") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *Client) SAdd(ctx context.Context, key string, members ...string) error {
	if len(members) == 0 {
		return nil
	}
	return c.do(ctx, c.underlying.B().Sadd().Key(key).Member(members...).Build()).Error()
}

func (c *Client) SRem(ctx context.Context, key string, members ...string) error {
	if len(members) == 0 {
		return nil
	}
	return c.do(ctx, c.underlying.B().Srem().Key(key).Member(members...).Build()).Error()
}

func (c *Client) SMembers(ctx context.Context, key string) ([]string, error) {
	return c.do(ctx, c.underlying.B().Smembers().Key(key).Build()).AsStrSlice()
}

func (c *Client) SIsMember(ctx context.Context, key, member string) (bool, error) {
	return c.do(ctx, c.underlying.B().Sismember().Key(key).Member(member).Build()).AsBool()
}

func milliseconds(ttl time.Duration) int64 {
	if ttl > 0 && ttl < time.Millisecond {
		return 1
	}
	return ttl.Milliseconds()
}
