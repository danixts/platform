package redis

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func expectTTL(t *testing.T, c *Client, key string, above, atMost time.Duration) {
	t.Helper()
	ttl, found, err := c.TTL(context.Background(), key)
	must(t, err)
	if !found || ttl <= above || ttl > atMost {
		t.Errorf("ttl of %s = %v, %v; want in (%v, %v]", key, ttl, found, above, atMost)
	}
}

func expectPersistent(t *testing.T, c *Client, key string) {
	t.Helper()
	ttl, found, err := c.TTL(context.Background(), key)
	must(t, err)
	if !found || ttl != NoExpiry {
		t.Errorf("ttl of %s = %v, %v; want no expiry", key, ttl, found)
	}
}

func expectMissing(t *testing.T, c *Client, key string) {
	t.Helper()
	exists, err := c.Exists(context.Background(), key)
	must(t, err)
	if exists {
		t.Errorf("%s exists", key)
	}
}

func expectWrongType(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "WRONGTYPE") {
		t.Errorf("error = %v, want WRONGTYPE", err)
	}
}

func expectRefused(t *testing.T, calls map[string]func(ctx context.Context, c *Client, key string) error) {
	t.Helper()
	c, ctx := newTestClient(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for name, call := range calls {
		key := testKey(t, name)
		if err := call(cancelled, c, key); !errors.Is(err, context.Canceled) {
			t.Errorf("%s with a cancelled context = %v", name, err)
		}
		expectMissing(t, c, key)
	}

	closed, _ := newTestClient(t)
	must(t, closed.Close())
	for name, call := range calls {
		if err := call(ctx, closed, testKey(t, name)); !errors.Is(err, ErrClosed) {
			t.Errorf("%s on a closed client = %v", name, err)
		}
	}
}
