package redis

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func expectList(t *testing.T, c *Client, key string, want ...string) {
	t.Helper()
	got, err := c.underlying.Do(context.Background(), c.underlying.B().Lrange().Key(key).Start(0).Stop(-1).Build()).AsStrSlice()
	must(t, err)
	if !slices.Equal(got, want) {
		t.Errorf("list %s = %q, want %q", key, got, want)
	}
}

func expectPopped(t *testing.T, got []string, err error, want ...string) {
	t.Helper()
	must(t, err)
	if got == nil || !slices.Equal(got, want) {
		t.Errorf("popped = %#v, want %q", got, want)
	}
}

func TestListPushRemoveAndPop(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	popped, err := c.ListPop(ctx, key, 3)
	expectPopped(t, popped, err)
	removed, err := c.ListRemove(ctx, key, "a")
	expectCount(t, removed, err, 0)
	must(t, c.ListPush(ctx, key, time.Minute))
	expectMissing(t, c, key)

	must(t, c.ListPush(ctx, key, time.Minute, "a", "b", "a"))
	expectList(t, c, key, "a", "b", "a")
	expectTTL(t, c, key, 58*time.Second, time.Minute)
	must(t, c.ListPush(ctx, key, time.Hour, "c", "a", ""))
	expectList(t, c, key, "a", "b", "a", "c", "a", "")
	expectTTL(t, c, key, 59*time.Minute, time.Hour)

	removed, err = c.ListRemove(ctx, key, "a")
	expectCount(t, removed, err, 3)
	expectList(t, c, key, "b", "c", "")

	popped, err = c.ListPop(ctx, key, 0)
	expectPopped(t, popped, err)
	popped, err = c.ListPop(ctx, key, -1)
	expectPopped(t, popped, err)
	popped, err = c.ListPop(ctx, key, 2)
	expectPopped(t, popped, err, "b", "c")
	popped, err = c.ListPop(ctx, key, 10)
	expectPopped(t, popped, err, "")
	expectMissing(t, c, key)

	for _, ttl := range []time.Duration{0, KeepTTL} {
		if err := c.ListPush(ctx, key, ttl, "a"); err == nil {
			t.Errorf("accepted ttl %v", ttl)
		}
		expectMissing(t, c, key)
	}

	big := testKey(t, "big")
	values := strings.Split(strings.Repeat("v ", 20000)+"last", " ")
	must(t, c.ListPush(ctx, big, time.Minute, values...))
	popped, err = c.ListPop(ctx, big, len(values))
	expectPopped(t, popped, err, values...)

	text := testKey(t, "text")
	must(t, c.Set(ctx, text, "v", 0))
	expectWrongType(t, c.ListPush(ctx, text, time.Minute, "a"))
	_, err = c.ListRemove(ctx, text, "v")
	expectWrongType(t, err)
	_, err = c.ListPop(ctx, text, 1)
	expectWrongType(t, err)
	expectValue(t, c, text, "v", true)
	expectPersistent(t, c, text)
	must(t, c.Delete(ctx, text))
}

func TestListPopHandsEachElementToOneCaller(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			if err := c.ListPush(ctx, key, time.Minute, strconv.Itoa(2*i), strconv.Itoa(2*i+1)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	var (
		mu  sync.Mutex
		all []string
	)
	for range 80 {
		wg.Go(func() {
			got, err := c.ListPop(ctx, key, 3)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			all = append(all, got...)
		})
	}
	wg.Wait()
	slices.Sort(all)
	if len(all) != 200 || len(slices.Compact(all)) != 200 {
		t.Errorf("popped %d elements with repeats", len(all))
	}
}

func TestListsRefused(t *testing.T) {
	expectRefused(t, map[string]func(ctx context.Context, c *Client, key string) error{
		"ListPush": func(ctx context.Context, c *Client, key string) error {
			return c.ListPush(ctx, key, time.Minute, "a")
		},
		"ListRemove": func(ctx context.Context, c *Client, key string) error {
			_, err := c.ListRemove(ctx, key, "a")
			return err
		},
		"ListPop": func(ctx context.Context, c *Client, key string) error {
			_, err := c.ListPop(ctx, key, 1)
			return err
		},
	})
}

func TestListsRunAtMostOnce(t *testing.T) {
	seeded := func(ctx context.Context, c *Client, key string) error {
		return c.ListPush(ctx, key, time.Minute, "a", "b")
	}
	runFaultCases(t, []faultCase{
		{
			name:    "ListPush",
			command: "EVAL",
			setup:   seeded,
			run: func(ctx context.Context, c *Client, key string) error {
				return c.ListPush(ctx, key, time.Minute, "c")
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				if executed {
					expectList(t, c, key, "a", "b", "c")
				} else {
					expectList(t, c, key, "a", "b")
				}
			},
		},
		{
			name:    "ListRemove",
			command: "LREM",
			setup:   seeded,
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.ListRemove(ctx, key, "a")
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				if executed {
					expectList(t, c, key, "b")
				} else {
					expectList(t, c, key, "a", "b")
				}
			},
		},
		{
			name:    "ListPop",
			command: "LPOP",
			setup:   seeded,
			run: func(ctx context.Context, c *Client, key string) error {
				_, err := c.ListPop(ctx, key, 1)
				return err
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				if executed {
					expectList(t, c, key, "b")
				} else {
					expectList(t, c, key, "a", "b")
				}
			},
		},
	})
}
