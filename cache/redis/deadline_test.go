package redis

import (
	"context"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Four connections of 1024 ring slots each hold 4096 commands.
const floodCallers = 6000

func warmConnections(t *testing.T, c *Client) {
	t.Helper()
	for i := range 100 {
		must(t, c.Set(context.Background(), testKey(t, strconv.Itoa(i)), "v", time.Minute))
	}
}

func flood(t *testing.T, c *Client) {
	t.Helper()
	const deadline = 200 * time.Millisecond
	var (
		wg        sync.WaitGroup
		worst     atomic.Int64
		succeeded atomic.Int32
	)
	prefix := testKey(t, "flood")
	for i := range floodCallers {
		wg.Go(func() {
			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			if err := c.Set(ctx, prefix+strconv.Itoa(i), "v", time.Minute); err == nil {
				succeeded.Add(1)
			}
			overrun := int64(time.Since(start) - deadline)
			for {
				seen := worst.Load()
				if overrun <= seen || worst.CompareAndSwap(seen, overrun) {
					return
				}
			}
		})
	}
	wg.Wait()
	t.Logf("max overrun %v over %d callers", time.Duration(worst.Load()), floodCallers)
	if n := succeeded.Load(); n != 0 {
		t.Errorf("%d commands succeeded against an unresponsive server", n)
	}
	if max := time.Duration(worst.Load()); max >= time.Second {
		t.Errorf("max overrun = %v, want < 1s", max)
	}
}

func waitForGoroutines(t *testing.T, limit int, within time.Duration) {
	t.Helper()
	start := time.Now()
	eventually(t, "goroutines to drain to "+strconv.Itoa(limit), within, func() bool {
		return runtime.NumGoroutine() <= limit
	})
	t.Logf("goroutines drained to %d (limit %d) in %v", runtime.NumGoroutine(), limit, time.Since(start))
}

func TestDeadlineWithFullRingOnPausedServer(t *testing.T) {
	c, ctx := newTestClient(t)
	name := container(t)
	warmConnections(t, c)
	baseline := runtime.NumGoroutine()

	docker(t, "pause", name)
	paused := true
	defer func() {
		if paused {
			docker(t, "unpause", name)
		}
	}()
	flood(t, c)
	docker(t, "unpause", name)
	paused = false

	eventually(t, "recovery", 10*time.Second, func() bool { return c.Ping(ctx) == nil })
	waitForGoroutines(t, baseline+10, 15*time.Second)
}

func TestDeadlineWithFullRingOnBlackHole(t *testing.T) {
	server := startProxy(t, serverAddress(t), nil)
	c, err := New(Config{URL: server.url()})
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	warmConnections(t, c)
	baseline := runtime.NumGoroutine()

	server.blackhole.Store(true)
	flood(t, c)

	waitForGoroutines(t, baseline+10, 30*time.Second)
	server.blackhole.Store(false)
	server.kill()
	eventually(t, "recovery", 10*time.Second, func() bool { return c.Ping(context.Background()) == nil })
}
