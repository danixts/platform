package redis

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

type counterWithTTL func(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error)

func expectCount(t *testing.T, got int64, err error, want int64) {
	t.Helper()
	must(t, err)
	if got != want {
		t.Errorf("count = %d, want %d", got, want)
	}
}

func inParallel(t *testing.T, calls int, run func() (int64, error)) []int64 {
	t.Helper()
	var wg sync.WaitGroup
	results := make([]int64, calls)
	for i := range calls {
		wg.Go(func() {
			got, err := run()
			if err != nil {
				t.Error(err)
			}
			results[i] = got
		})
	}
	wg.Wait()
	slices.Sort(results)
	return results
}

func expectSequence(t *testing.T, got []int64) {
	t.Helper()
	for i, value := range got {
		if value != int64(i+1) {
			t.Fatalf("results = %v, want every number from 1 to %d once", got, len(got))
		}
	}
}

func TestIncrBy(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	got, err := c.IncrBy(ctx, key, 5)
	expectCount(t, got, err, 5)
	got, err = c.IncrBy(ctx, key, -7)
	expectCount(t, got, err, -2)
	expectValue(t, c, key, "-2", true)
	expectPersistent(t, c, key)

	must(t, c.Expire(ctx, key, time.Minute))
	got, err = c.IncrBy(ctx, key, 2)
	expectCount(t, got, err, 0)
	expectTTL(t, c, key, 58*time.Second, time.Minute)

	set := testKey(t, "set")
	must(t, c.SAdd(ctx, set, "x"))
	_, err = c.IncrBy(ctx, set, 1)
	expectWrongType(t, err)
	must(t, c.Delete(ctx, key, set))
}

func TestCountersWithTTL(t *testing.T) {
	c, ctx := newTestClient(t)
	for name, tc := range map[string]struct {
		incr    counterWithTTL
		renewed bool
	}{
		"fixed window": {c.IncrWithTTL, false},
		"refreshed":    {c.IncrRefreshTTL, true},
	} {
		t.Run(name, func(t *testing.T) {
			key := testKey(t, "k")
			got, err := tc.incr(ctx, key, 3, time.Minute)
			expectCount(t, got, err, 3)
			expectTTL(t, c, key, 58*time.Second, time.Minute)

			got, err = tc.incr(ctx, key, 1, time.Hour)
			expectCount(t, got, err, 4)
			if tc.renewed {
				expectTTL(t, c, key, 59*time.Minute, time.Hour)
			} else {
				expectTTL(t, c, key, 50*time.Second, time.Minute)
			}

			healed := testKey(t, "healed")
			must(t, c.Set(ctx, healed, "10", 0))
			got, err = tc.incr(ctx, healed, -1, time.Minute)
			expectCount(t, got, err, 9)
			expectTTL(t, c, healed, 58*time.Second, time.Minute)

			large := testKey(t, "large")
			got, err = tc.incr(ctx, large, 1<<53+1, time.Minute)
			expectCount(t, got, err, 1<<53+1)

			short := testKey(t, "short")
			got, err = tc.incr(ctx, short, 1, 200*time.Millisecond)
			expectCount(t, got, err, 1)
			eventually(t, "counter expiry", 2*time.Second, func() bool {
				exists, err := c.Exists(ctx, short)
				return err == nil && !exists
			})

			for _, ttl := range []time.Duration{0, KeepTTL} {
				invalid := testKey(t, "invalid")
				if _, err := tc.incr(ctx, invalid, 1, ttl); err == nil {
					t.Errorf("accepted ttl %v", ttl)
				}
				expectMissing(t, c, invalid)
			}

			set := testKey(t, "set")
			must(t, c.SAdd(ctx, set, "x"))
			_, err = tc.incr(ctx, set, 1, time.Minute)
			expectWrongType(t, err)
			expectPersistent(t, c, set)

			text := testKey(t, "text")
			must(t, c.Set(ctx, text, "abc", 0))
			if _, err := tc.incr(ctx, text, 1, time.Minute); err == nil {
				t.Error("incremented a text value")
			}
			expectValue(t, c, text, "abc", true)
			expectPersistent(t, c, text)

			parallel := testKey(t, "parallel")
			expectSequence(t, inParallel(t, 100, func() (int64, error) { return tc.incr(ctx, parallel, 1, time.Minute) }))
			expectTTL(t, c, parallel, 50*time.Second, time.Minute)

			must(t, c.Delete(ctx, key, healed, large, set, text, parallel))
		})
	}
}

func TestSlidingWindowAdd(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	for want := int64(1); want <= 3; want++ {
		got, err := c.SlidingWindowAdd(ctx, key, time.Second)
		expectCount(t, got, err, want)
	}
	expectTTL(t, c, key, 500*time.Millisecond, time.Second)

	time.Sleep(600 * time.Millisecond)
	got, err := c.SlidingWindowAdd(ctx, key, time.Second)
	expectCount(t, got, err, 4)
	time.Sleep(600 * time.Millisecond)
	got, err = c.SlidingWindowAdd(ctx, key, time.Second)
	expectCount(t, got, err, 2)
	eventually(t, "window expiry", 3*time.Second, func() bool {
		exists, err := c.Exists(ctx, key)
		return err == nil && !exists
	})

	parallel := testKey(t, "parallel")
	expectSequence(t, inParallel(t, 200, func() (int64, error) { return c.SlidingWindowAdd(ctx, parallel, time.Minute) }))
	members, err := c.Eval(ctx, `return redis.call('ZCARD', KEYS[1])`, []string{parallel})
	expectCount(t, members, err, 200)

	for _, window := range []time.Duration{0, -time.Second} {
		invalid := testKey(t, "invalid"+strconv.Itoa(int(window)))
		if _, err := c.SlidingWindowAdd(ctx, invalid, window); err == nil {
			t.Errorf("accepted window %v", window)
		}
		expectMissing(t, c, invalid)
	}

	text := testKey(t, "text")
	must(t, c.Set(ctx, text, "v", 0))
	_, err = c.SlidingWindowAdd(ctx, text, time.Minute)
	expectWrongType(t, err)
	expectValue(t, c, text, "v", true)
	expectPersistent(t, c, text)
	must(t, c.Delete(ctx, parallel, text))
}

func TestCountersRefused(t *testing.T) {
	expectRefused(t, map[string]func(ctx context.Context, c *Client, key string) error{
		"IncrBy": func(ctx context.Context, c *Client, key string) error { _, err := c.IncrBy(ctx, key, 1); return err },
		"IncrWithTTL": func(ctx context.Context, c *Client, key string) error {
			_, err := c.IncrWithTTL(ctx, key, 1, time.Minute)
			return err
		},
		"IncrRefreshTTL": func(ctx context.Context, c *Client, key string) error {
			_, err := c.IncrRefreshTTL(ctx, key, 1, time.Minute)
			return err
		},
		"SlidingWindowAdd": func(ctx context.Context, c *Client, key string) error {
			_, err := c.SlidingWindowAdd(ctx, key, time.Minute)
			return err
		},
	})
}

func TestCountersRunAtMostOnce(t *testing.T) {
	counted := func(t *testing.T, c *Client, key string, executed bool) {
		expectValue(t, c, key, pick(executed, "1", ""), executed)
	}
	runFaultCases(t, []faultCase{
		{
			name:    "IncrBy",
			command: "INCRBY",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.IncrBy(ctx, key, 1)
				return err
			},
			verify: counted,
		},
		{
			name:    "IncrWithTTL",
			command: "EVAL",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.IncrWithTTL(ctx, key, 1, time.Minute)
				return err
			},
			verify: counted,
		},
		{
			name:    "IncrRefreshTTL",
			command: "EVAL",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.IncrRefreshTTL(ctx, key, 1, time.Minute)
				return err
			},
			verify: counted,
		},
		{
			name:    "SlidingWindowAdd",
			command: "EVAL",
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.SlidingWindowAdd(ctx, key, time.Minute)
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				got, err := c.Eval(context.Background(), `return redis.call('ZCARD', KEYS[1])`, []string{key})
				must(t, err)
				if want := pick(executed, "1", "0"); strconv.FormatInt(got, 10) != want {
					t.Errorf("members = %d, want %s", got, want)
				}
			},
		},
	})
}
