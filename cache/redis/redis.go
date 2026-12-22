package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	defaultPingTimeout = 3 * time.Second
	commandTimeout     = 3 * time.Second
	maxReadRetries     = 3
	minRetryBackoff    = 8 * time.Millisecond
	pipelineMultiplex  = 2
)

const KeepTTL time.Duration = -1

const NoExpiry time.Duration = -1

var errNotDialed = errors.New("platform/cache/redis: not connected yet")

const compareAndDeleteScript = `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0`

type Config struct {
	URL         string
	PingTimeout time.Duration
	LazyConnect bool
}

type Client struct {
	underlying valkey.Client
	lifetime   context.Context
	shutdown   context.CancelFunc
	outage     outage
	pops       sync.RWMutex
}

func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("platform/cache/redis: empty URL")
	}
	if cfg.PingTimeout == 0 {
		cfg.PingTimeout = defaultPingTimeout
	}
	lifetime, shutdown := context.WithCancel(context.Background())
	opts, err := clientOptions(cfg.URL)
	if err != nil {
		shutdown()
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	opts.DialCtxFn = dialGreeted(lifetime, opts.DialCtxFn)
	if cfg.LazyConnect {
		underlying, err := connectLater(opts)
		if err != nil {
			shutdown()
			return nil, fmt.Errorf("open redis: %w", err)
		}
		return &Client{underlying: underlying, lifetime: lifetime, shutdown: shutdown}, nil
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), cfg.PingTimeout)
	defer cancel()
	underlying, err := connect(pingCtx, opts)
	for retry := new(outage); unavailable(pingCtx, err) && retry.wait(pingCtx); {
		underlying, err = connect(pingCtx, opts)
	}
	if err != nil {
		shutdown()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	client := &Client{underlying: underlying, lifetime: lifetime, shutdown: shutdown}

	if err := client.Ping(pingCtx); err != nil {
		shutdown()
		go underlying.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return client, nil
}

func connectLater(opts valkey.ClientOption) (valkey.Client, error) {
	var opened atomic.Bool
	dial := opts.DialCtxFn
	opts.DialCtxFn = func(ctx context.Context, address string, dialer *net.Dialer, config *tls.Config) (net.Conn, error) {
		if !opened.Load() {
			return nil, &unsentError{errNotDialed}
		}
		return dial(ctx, address, dialer, config)
	}
	client, err := valkey.NewClient(opts)
	opened.Store(true)
	if client != nil && errors.Is(err, errNotDialed) {
		return client, nil
	}
	if client != nil {
		client.Close()
	}
	return nil, err
}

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
	if opts.ConnWriteTimeout == 0 {
		opts.ConnWriteTimeout = commandTimeout
	}
	if opts.Dialer.Timeout == 0 {
		opts.Dialer.Timeout = commandTimeout
	}
	return opts, nil
}

func retryDelay(attempts int, _ valkey.Completed, _ error) time.Duration {
	if attempts > maxReadRetries {
		return -1
	}
	return minRetryBackoff << (attempts - 1)
}

func (c *Client) do(ctx context.Context, cmd valkey.Completed) valkey.ValkeyResult {
	if c.lifetime.Err() != nil {
		return valkey.NewErrorResult(ErrClosed)
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	return c.run(ctx, cmd.Pin(), c.attempt)
}

func (c *Client) run(ctx context.Context, cmd valkey.Completed, send func(context.Context, valkey.Completed) valkey.ValkeyResult) valkey.ValkeyResult {
	for {
		reply := send(ctx, cmd)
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
	c.pops.Lock()
	defer c.pops.Unlock()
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

type Lookup struct {
	Value string
	Found bool
}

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

func (c *Client) CompareAndDelete(ctx context.Context, key, value string) (bool, error) {
	deleted, err := c.Eval(ctx, compareAndDeleteScript, []string{key}, value)
	if err != nil {
		return false, err
	}
	return deleted == 1, nil
}

func (c *Client) Eval(ctx context.Context, script string, keys []string, args ...string) (int64, error) {
	return c.eval(ctx, script, keys, args...).AsInt64()
}

func (c *Client) eval(ctx context.Context, script string, keys []string, args ...string) valkey.ValkeyResult {
	cmd := c.underlying.B().Eval().Script(script).Numkeys(int64(len(keys))).Key(keys...).Arg(args...).Build()
	return c.do(ctx, cmd)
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
