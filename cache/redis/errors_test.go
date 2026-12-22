package redis

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"
)

func TestErrorsAreNotReportedAsMissing(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "set")
	must(t, c.SAdd(ctx, key, "a"))
	t.Cleanup(func() { _ = c.Delete(context.Background(), key+":renamed") })

	_, found, err := c.Get(ctx, key)
	if reply, ok := valkey.IsValkeyErr(err); !ok || !strings.HasPrefix(reply.Error(), "WRONGTYPE") || found {
		t.Errorf("Get on a set = %v, %v", found, err)
	}
	if _, found, err := c.TTL(ctx, key); err != nil || !found {
		t.Errorf("TTL on a set = %v, %v", found, err)
	}
	if exists, err := c.Exists(ctx, key); err != nil || !exists {
		t.Errorf("Exists on a set = %v, %v", exists, err)
	}
	if claimed, err := c.SetNX(ctx, key, "v", time.Minute); err != nil || claimed {
		t.Errorf("SetNX on a set = %v, %v", claimed, err)
	}
	if renamed, err := c.Rename(ctx, key, key+":renamed"); err != nil || !renamed {
		t.Errorf("Rename of a set = %v, %v", renamed, err)
	}

	closed, _ := newTestClient(t)
	must(t, closed.Close())
	calls := map[string]func() error{
		"Get":    func() error { _, _, err := closed.Get(ctx, key); return err },
		"TTL":    func() error { _, _, err := closed.TTL(ctx, key); return err },
		"Exists": func() error { _, err := closed.Exists(ctx, key); return err },
		"SetNX":  func() error { _, err := closed.SetNX(ctx, key, "v", time.Minute); return err },
		"Rename": func() error { _, err := closed.Rename(ctx, key, key+":other"); return err },
	}
	for name, call := range calls {
		if err := call(); err == nil {
			t.Errorf("%s on a closed client returned no error", name)
		}
	}
}
