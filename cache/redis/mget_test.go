package redis

import (
	"slices"
	"testing"
	"time"
)

func TestMGet(t *testing.T) {
	c, ctx := newTestClient(t)
	first, empty, missing, set := testKey(t, "first"), testKey(t, "empty"), testKey(t, "missing"), testKey(t, "set")
	must(t, c.Set(ctx, first, "1", time.Minute))
	must(t, c.Set(ctx, empty, "", time.Minute))
	must(t, c.SAdd(ctx, set, "member"))

	got, err := c.MGet(ctx, first, missing, empty, set, first)
	must(t, err)
	want := []Lookup{{"1", true}, {}, {"", true}, {}, {"1", true}}
	if !slices.Equal(got, want) {
		t.Fatalf("mget = %+v, want %+v", got, want)
	}
	none, err := c.MGet(ctx)
	must(t, err)
	if len(none) != 0 {
		t.Fatalf("mget without keys = %+v", none)
	}
	must(t, c.Delete(ctx, first, empty, set))
	must(t, c.Close())
	if got, err := c.MGet(ctx, first); err == nil || got != nil {
		t.Fatalf("closed client = %+v, %v", got, err)
	}
}
