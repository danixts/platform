package redis

import (
	"context"
	"maps"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func expectFields(t *testing.T, c *Client, key string, want map[string]string) {
	t.Helper()
	got, err := c.HGetAll(context.Background(), key)
	must(t, err)
	if !maps.Equal(got, want) {
		t.Errorf("hash %s = %v, want %v", key, got, want)
	}
}

func TestSetIfExists(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	updated, err := c.SetIfExists(ctx, key, "v", time.Minute)
	must(t, err)
	if updated {
		t.Error("updated a missing key")
	}
	expectMissing(t, c, key)

	must(t, c.Set(ctx, key, "old", 0))
	for _, step := range []struct {
		value         string
		ttl           time.Duration
		above, atMost time.Duration
	}{
		{"seconds", time.Minute, 58 * time.Second, time.Minute},
		{"kept", KeepTTL, 50 * time.Second, time.Minute},
		{"fraction", 1500 * time.Millisecond, time.Second, 1500 * time.Millisecond},
	} {
		updated, err = c.SetIfExists(ctx, key, step.value, step.ttl)
		must(t, err)
		if !updated {
			t.Errorf("%s: not updated", step.value)
		}
		expectValue(t, c, key, step.value, true)
		expectTTL(t, c, key, step.above, step.atMost)
	}
	updated, err = c.SetIfExists(ctx, key, "forever", 0)
	must(t, err)
	if !updated {
		t.Error("forever: not updated")
	}
	expectValue(t, c, key, "forever", true)
	expectPersistent(t, c, key)

	set := testKey(t, "set")
	must(t, c.SAdd(ctx, set, "x"))
	updated, err = c.SetIfExists(ctx, set, "v", 0)
	must(t, err)
	if !updated {
		t.Error("SET XX replaces a key of any type")
	}
	expectValue(t, c, set, "v", true)
	must(t, c.Delete(ctx, key, set))
}

func TestSetAndDelete(t *testing.T) {
	c, ctx := newTestClient(t)
	key, first, second, absent := testKey(t, "k"), testKey(t, "a"), testKey(t, "b"), testKey(t, "c")

	must(t, c.Set(ctx, first, "1", 0))
	must(t, c.SAdd(ctx, second, "x"))
	must(t, c.SetAndDelete(ctx, key, "v", time.Minute, first, second, absent))
	expectValue(t, c, key, "v", true)
	expectTTL(t, c, key, 58*time.Second, time.Minute)
	expectMissing(t, c, first)
	expectMissing(t, c, second)

	must(t, c.Set(ctx, first, "1", 0))
	must(t, c.SetAndDelete(ctx, key, "kept", KeepTTL, key, first))
	expectValue(t, c, key, "kept", true)
	expectTTL(t, c, key, 50*time.Second, time.Minute)
	expectMissing(t, c, first)

	must(t, c.SetAndDelete(ctx, key, "forever", 0))
	expectValue(t, c, key, "forever", true)
	expectPersistent(t, c, key)

	many := make([]string, 20000)
	for i := range many {
		many[i] = testKey(t, strconv.Itoa(i))
	}
	must(t, c.Set(ctx, many[len(many)-1], "v", time.Minute))
	must(t, c.SetAndDelete(ctx, key, "after", time.Minute, many...))
	expectValue(t, c, key, "after", true)
	expectMissing(t, c, many[len(many)-1])
	must(t, c.Delete(ctx, key))
}

func TestSetAndDeleteIsAtomic(t *testing.T) {
	c, ctx := newTestClient(t)
	key, old := testKey(t, "new"), testKey(t, "old")
	must(t, c.Set(ctx, old, "v", time.Minute))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			seen, err := c.MGet(ctx, key, old)
			if err != nil {
				t.Error(err)
				return
			}
			if seen[0].Found == seen[1].Found {
				t.Errorf("half applied: new=%v old=%v", seen[0].Found, seen[1].Found)
				return
			}
		}
	})
	for range 200 {
		must(t, c.SetAndDelete(ctx, key, "v", time.Minute, old))
		must(t, c.SetAndDelete(ctx, old, "v", time.Minute, key))
	}
	close(stop)
	wg.Wait()
	must(t, c.Delete(ctx, key, old))
}

func TestSetMany(t *testing.T) {
	c, ctx := newTestClient(t)
	first, second := testKey(t, "a"), testKey(t, "b")

	must(t, c.SetMany(ctx, nil, time.Minute))
	for _, step := range []struct {
		value string
		ttl   time.Duration
		check func(key string)
	}{
		{"ttl", time.Minute, func(key string) { expectTTL(t, c, key, 58*time.Second, time.Minute) }},
		{"kept", KeepTTL, func(key string) { expectTTL(t, c, key, 50*time.Second, time.Minute) }},
		{"forever", 0, func(key string) { expectPersistent(t, c, key) }},
		{"fraction", 1500 * time.Millisecond, func(key string) { expectTTL(t, c, key, time.Second, 1500*time.Millisecond) }},
	} {
		must(t, c.SetMany(ctx, map[string]string{first: step.value + "1", second: step.value + "2"}, step.ttl))
		expectValue(t, c, first, step.value+"1", true)
		expectValue(t, c, second, step.value+"2", true)
		step.check(first)
		step.check(second)
	}

	prefix := testKey(t, "many:")
	for _, ttl := range []time.Duration{0, time.Minute} {
		values := make(map[string]string, 20000)
		for i := range 20000 {
			values[prefix+strconv.Itoa(i)] = strconv.Itoa(i) + ttl.String()
		}
		must(t, c.SetMany(ctx, values, ttl))
		expectValue(t, c, prefix+"19999", "19999"+ttl.String(), true)
	}
	keys, err := c.Scan(ctx, prefix+"*", 1000)
	must(t, err)
	must(t, c.Delete(ctx, append(keys, first, second)...))
}

func TestSetManyIsAtomic(t *testing.T) {
	c, ctx := newTestClient(t)
	first, second := testKey(t, "a"), testKey(t, "b")
	for _, ttl := range []time.Duration{0, time.Minute} {
		must(t, c.SetMany(ctx, map[string]string{first: "0", second: "0"}, ttl))
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 300 {
				value := strconv.Itoa(i)
				if err := c.SetMany(ctx, map[string]string{first: value, second: value}, ttl); err != nil {
					t.Error(err)
				}
			}
		})
		wg.Go(func() {
			for range 300 {
				seen, err := c.MGet(ctx, first, second)
				if err != nil {
					t.Error(err)
					return
				}
				if seen[0].Value != seen[1].Value {
					t.Errorf("half applied: %q and %q", seen[0].Value, seen[1].Value)
					return
				}
			}
		})
		wg.Wait()
	}
	must(t, c.Delete(ctx, first, second))
}

func TestHSetWithTTL(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	must(t, c.HSetWithTTL(ctx, key, map[string]string{"a": "1", "b": ""}, time.Minute))
	expectFields(t, c, key, map[string]string{"a": "1", "b": ""})
	expectTTL(t, c, key, 58*time.Second, time.Minute)
	must(t, c.HSetWithTTL(ctx, key, map[string]string{"b": "2", "c": "3"}, time.Hour))
	expectFields(t, c, key, map[string]string{"a": "1", "b": "2", "c": "3"})
	expectTTL(t, c, key, 59*time.Minute, time.Hour)

	big := testKey(t, "big")
	fields := make(map[string]string, 20000)
	for i := range 20000 {
		fields[strconv.Itoa(i)] = "v"
	}
	must(t, c.HSetWithTTL(ctx, big, fields, time.Minute))
	expectFields(t, c, big, fields)

	empty := testKey(t, "empty")
	if err := c.HSetWithTTL(ctx, empty, map[string]string{}, time.Minute); err == nil || !strings.Contains(err.Error(), "no fields") {
		t.Errorf("empty map = %v", err)
	}
	expectMissing(t, c, empty)
	for _, ttl := range []time.Duration{0, KeepTTL} {
		if err := c.HSetWithTTL(ctx, empty, map[string]string{"a": "1"}, ttl); err == nil {
			t.Errorf("accepted ttl %v", ttl)
		}
		expectMissing(t, c, empty)
	}

	text := testKey(t, "text")
	must(t, c.Set(ctx, text, "v", 0))
	expectWrongType(t, c.HSetWithTTL(ctx, text, map[string]string{"a": "1"}, time.Minute))
	expectValue(t, c, text, "v", true)
	expectPersistent(t, c, text)
	must(t, c.Delete(ctx, key, big, text))
}

func TestWritesRefused(t *testing.T) {
	expectRefused(t, map[string]func(ctx context.Context, c *Client, key string) error{
		"SetIfExists": func(ctx context.Context, c *Client, key string) error {
			_, err := c.SetIfExists(ctx, key, "v", time.Minute)
			return err
		},
		"SetAndDelete": func(ctx context.Context, c *Client, key string) error {
			return c.SetAndDelete(ctx, key, "v", time.Minute, key+"old")
		},
		"SetMany": func(ctx context.Context, c *Client, key string) error {
			return c.SetMany(ctx, map[string]string{key: "v"}, time.Minute)
		},
		"HSetWithTTL": func(ctx context.Context, c *Client, key string) error {
			return c.HSetWithTTL(ctx, key, map[string]string{"a": "1"}, time.Minute)
		},
	})
}

func TestWritesRunAtMostOnce(t *testing.T) {
	seeded := func(ctx context.Context, c *Client, key string) error {
		return c.Set(ctx, key, "old", time.Minute)
	}
	replaced := func(t *testing.T, c *Client, key string, executed bool) {
		expectValue(t, c, key, pick(executed, "v", "old"), true)
	}
	created := func(t *testing.T, c *Client, key string, executed bool) {
		expectValue(t, c, key, pick(executed, "v", ""), executed)
	}
	runFaultCases(t, []faultCase{
		{
			name:    "SetIfExists",
			command: "SET",
			setup:   seeded,
			run: func(ctx context.Context, c *Client, key string) error {
				updated, err := c.SetIfExists(ctx, key, "v", time.Minute)
				if updated {
					t.Error("reported an update despite the lost reply")
				}
				return err
			},
			verify: replaced,
		},
		{
			name:    "SetAndDelete",
			command: "EVAL",
			setup:   seeded,
			run: func(ctx context.Context, c *Client, key string) error {
				return c.SetAndDelete(ctx, key, "v", time.Minute, key+"old")
			},
			verify: replaced,
		},
		{
			name:    "SetAndDelete without keys to delete",
			command: "SET",
			run: func(ctx context.Context, c *Client, key string) error {
				return c.SetAndDelete(ctx, key, "v", time.Minute)
			},
			verify: created,
		},
		{
			name:    "SetMany",
			command: "MSET",
			run: func(ctx context.Context, c *Client, key string) error {
				return c.SetMany(ctx, map[string]string{key: "v"}, 0)
			},
			verify: created,
		},
		{
			name:    "SetMany with ttl",
			command: "EVAL",
			run: func(ctx context.Context, c *Client, key string) error {
				return c.SetMany(ctx, map[string]string{key: "v"}, time.Minute)
			},
			verify: created,
		},
		{
			name:    "HSetWithTTL",
			command: "EVAL",
			run: func(ctx context.Context, c *Client, key string) error {
				return c.HSetWithTTL(ctx, key, map[string]string{"a": "1"}, time.Minute)
			},
			verify: func(t *testing.T, c *Client, key string, executed bool) {
				want := map[string]string{}
				if executed {
					want["a"] = "1"
				}
				expectFields(t, c, key, want)
			},
		},
	})
}
