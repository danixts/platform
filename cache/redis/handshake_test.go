package redis

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

// Half of the callers have a deadline shorter than the handshake. The others
// have time to spare and must not inherit it.
func TestShortDeadlineDoesNotFailOtherCallers(t *testing.T) {
	c, ctx := newTestClient(t)
	name := container(t)
	key := testKey(t, "k")
	for round := range 3 {
		must(t, c.Ping(ctx))
		p := startProxy(t, serverAddress(t), nil)
		shared, err := New(Config{URL: p.url()})
		must(t, err)
		warmConnections(t, shared)
		docker(t, "pause", name)
		p.kill()

		var wg sync.WaitGroup
		for i := range 48 {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * time.Millisecond)
				short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
				_, _ = shared.Incr(short, key+"short")
			})
			wg.Go(func() {
				time.Sleep(time.Duration(i) * time.Millisecond)
				if _, err := shared.Incr(ctx, key+"patient"); err != nil {
					t.Errorf("round %d: patient caller failed: %v", round, err)
				}
			})
		}
		time.Sleep(600 * time.Millisecond)
		docker(t, "unpause", name)
		wg.Wait()
		must(t, shared.Close())
	}
	expectValue(t, c, key+"patient", "144", true)
	must(t, c.Delete(ctx, key+"patient", key+"short"))
}

func TestHungHandshakeIsAbandoned(t *testing.T) {
	p := startProxy(t, serverAddress(t), nil)
	c, err := New(Config{URL: p.url()})
	must(t, err)
	defer func() { _ = c.Close() }()
	p.blackhole.Store(true)
	p.kill()
	time.AfterFunc(500*time.Millisecond, func() { p.blackhole.Store(false) })
	begin := time.Now()
	if _, err := c.Incr(context.Background(), testKey(t, "k")); err != nil {
		t.Fatalf("incr after %v: %v", time.Since(begin), err)
	}
}

func TestOutageErrorIdentity(t *testing.T) {
	p := startProxy(t, serverAddress(t), nil)
	c, err := New(Config{URL: p.url()})
	must(t, err)
	p.close()
	time.Sleep(100 * time.Millisecond)

	short, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err = c.Incr(short, "k")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("deadline during an outage = %v", err)
	}
	if _, ok := errors.AsType[*net.OpError](err); !ok {
		t.Errorf("the cause is lost: %v", err)
	}
	must(t, c.Close())
	if _, err := c.Incr(context.Background(), "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("closed client = %v", err)
	}
}

func TestScriptErrorIsNotTakenForLoading(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")
	script := `redis.call('INCR', KEYS[1]) return redis.error_reply('LOADING fake')`
	if _, err := c.Eval(ctx, script, []string{key}); err == nil {
		t.Fatal("script error was swallowed")
	}
	expectValue(t, c, key, "1", true)
	must(t, c.Delete(ctx, key))
}

func TestClosedClientReportsErrClosed(t *testing.T) {
	c, ctx := newTestClient(t)
	warmConnections(t, c)
	must(t, c.Close())
	for range 20 {
		if _, err := c.Incr(ctx, "k"); !errors.Is(err, ErrClosed) {
			t.Fatalf("closed client = %v", err)
		}
	}
}
