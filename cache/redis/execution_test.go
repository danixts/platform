package redis

import (
	"cmp"
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type faultCase struct {
	name    string
	command string
	setup   func(ctx context.Context, c *Client, key string) error
	run     func(ctx context.Context, c *Client, key string) error
	verify  func(t *testing.T, c *Client, key string, executed bool)
}

func expectValue(t *testing.T, c *Client, key, want string, wantFound bool) {
	t.Helper()
	got, found, err := c.Get(context.Background(), key)
	must(t, err)
	if got != want || found != wantFound {
		t.Errorf("%s = %q, %v; want %q, %v", key, got, found, want, wantFound)
	}
}

func pick(executed bool, after, before string) string {
	if executed {
		return after
	}
	return before
}

func TestNoDoubleExecution(t *testing.T) {
	var published atomic.Int32

	cases := []faultCase{
		{
			command: "SET",
			run: func(ctx context.Context, c *Client, key string) error {
				claimed, err := c.SetNX(ctx, key, "v", time.Minute)
				if claimed {
					t.Error("claimed despite the lost reply")
				}
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				expectValue(t, c, key, pick(executed, "v", ""), executed)
			},
		},
		{
			command: "INCR",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.Incr(ctx, key)
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				expectValue(t, c, key, pick(executed, "1", ""), executed)
			},
		},
		{
			command: "PUBLISH",
			run: func(ctx context.Context, c *Client, key string) error {
				return c.Publish(ctx, key, "m")
			},
			setup: func(ctx context.Context, c *Client, key string) error {
				published.Store(0)
				subscribed := make(chan struct{}, 1)
				subCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = c.Subscribe(subCtx, key, Listener{
						OnSubscribe: func() { subscribed <- struct{}{} },
						OnMessage:   func(string) { published.Add(1) },
					})
				}()
				t.Cleanup(func() { cancel(); <-done })
				select {
				case <-subscribed:
					return nil
				case <-time.After(5 * time.Second):
					return context.DeadlineExceeded
				}
			},
			verify: func(t *testing.T, _ *Client, _ string, executed bool) {
				time.Sleep(200 * time.Millisecond)
				want := int32(0)
				if executed {
					want = 1
				}
				if got := published.Load(); got != want {
					t.Errorf("messages = %d, want %d", got, want)
				}
			},
		},
		{
			command: "EVAL",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.Eval(ctx, "return redis.call('INCR', KEYS[1])", []string{key})
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				expectValue(t, c, key, pick(executed, "1", ""), executed)
			},
		},
		{
			command: "RENAME",
			setup: func(ctx context.Context, c *Client, key string) error {
				return c.Set(ctx, key, "v", time.Minute)
			},
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.Rename(ctx, key, key+":new")
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				expectValue(t, c, key, pick(executed, "", "v"), !executed)
				expectValue(t, c, key+":new", pick(executed, "v", ""), executed)
			},
		},
		{
			command: "HINCRBY",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.HIncrBy(ctx, key, "f", 1)
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				fields, err := c.HGetAll(context.Background(), key)
				must(t, err)
				if got, want := fields["f"], pick(executed, "1", ""); got != want {
					t.Errorf("field = %q, want %q", got, want)
				}
			},
		},
	}

	runFaultCases(t, cases)
}

func runFaultCases(t *testing.T, cases []faultCase) {
	t.Helper()
	direct, ctx := newTestClient(t)
	faults := map[string]proxyAction{"reply lost": cutAfterExecution, "cut before forwarding": cutBeforeForward}
	for _, tc := range cases {
		for name, fault := range faults {
			t.Run(cmp.Or(tc.name, tc.command)+"/"+name, func(t *testing.T) {
				server := startProxy(t, serverAddress(t), nil)
				c, err := New(Config{URL: server.url()})
				must(t, err)
				t.Cleanup(func() { _ = c.Close() })

				key := testKey(t, "k")
				if tc.setup != nil {
					must(t, tc.setup(ctx, direct, key))
				}
				var sent atomic.Int32
				server.on(func(args []string) proxyAction {
					if args[0] != tc.command {
						return forwardCommand
					}
					sent.Add(1)
					return fault
				})

				err = tc.run(ctx, c, key)
				if err == nil {
					t.Error("no error reached the caller")
				} else if strings.Contains(err.Error(), "no such key") {
					t.Errorf("command ran twice: %v", err)
				}
				time.Sleep(300 * time.Millisecond)
				if n := sent.Load(); n != 1 {
					t.Errorf("client sent the command %d times", n)
				}
				tc.verify(t, direct, key, fault == cutAfterExecution)
			})
		}
	}
}
