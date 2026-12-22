package redis

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func refusedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	address := listener.Addr().String()
	must(t, listener.Close())
	return address
}

type silentServer struct {
	address  string
	accepted atomic.Int32
	open     atomic.Int32
}

func startSilentServer(t *testing.T) *silentServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	server := &silentServer{address: listener.Addr().String()}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server.accepted.Add(1)
			server.open.Add(1)
			go func() {
				defer server.open.Add(-1)
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return server
}

func lazyClient(t *testing.T, url string) *Client {
	t.Helper()
	start := time.Now()
	c, err := New(Config{URL: url, LazyConnect: true})
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("New took %v", elapsed)
	}
	return c
}

func TestLazyConnectRejectsBadURL(t *testing.T) {
	for _, url := range []string{"", "http://localhost", "redis://localhost:6379/x"} {
		if c, err := New(Config{URL: url, LazyConnect: true}); err == nil {
			_ = c.Close()
			t.Errorf("accepted %q", url)
		}
	}
}

func TestLazyConnectRejectsSentinel(t *testing.T) {
	if c, err := New(Config{URL: "redis://" + refusedAddress(t) + "?master_set=main", LazyConnect: true}); err == nil {
		_ = c.Close()
		t.Error("accepted a sentinel url")
	}
}

func TestLazyConnectDoesNotTouchTheServer(t *testing.T) {
	server := startSilentServer(t)
	lazyClient(t, "redis://"+server.address)
	time.Sleep(200 * time.Millisecond)
	if got := server.accepted.Load(); got != 0 {
		t.Errorf("New opened %d connections", got)
	}
}

func TestLazyClientWithoutServer(t *testing.T) {
	before := runtime.NumGoroutine()
	for name, address := range map[string]string{"refused": refusedAddress(t), "silent": startSilentServer(t).address} {
		t.Run(name, func(t *testing.T) {
			c := lazyClient(t, "redis://"+address)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := c.Set(ctx, "k", "v", 0); err == nil || errors.Is(err, ErrClosed) {
				t.Errorf("set without a server = %v", err)
			}
			if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
				t.Errorf("the deadline was ignored: %v", elapsed)
			}
			must(t, c.Close())
			if _, err := c.Incr(context.Background(), "k"); !errors.Is(err, ErrClosed) {
				t.Errorf("closed client = %v", err)
			}
		})
	}
	waitForGoroutines(t, before+4, 10*time.Second)
}

func TestLazyClientClosedBeforeFirstUse(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 20 {
		c := lazyClient(t, "redis://"+refusedAddress(t))
		must(t, c.Close())
		if _, _, err := c.Get(context.Background(), "k"); !errors.Is(err, ErrClosed) {
			t.Fatalf("closed client = %v", err)
		}
		if err := c.Subscribe(context.Background(), "ch", Listener{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("subscribe on a closed client = %v", err)
		}
	}
	waitForGoroutines(t, before+2, 10*time.Second)
}

func TestCloseWhileConnecting(t *testing.T) {
	for name, scheme := range map[string]string{
		"during the greeting":      "redis://",
		"during the tls handshake": "rediss://",
	} {
		t.Run(name, func(t *testing.T) {
			before := runtime.NumGoroutine()
			server := startSilentServer(t)
			c := lazyClient(t, scheme+server.address+"?dial_timeout=20s")
			done := make(chan error, 1)
			go func() { done <- c.Set(context.Background(), "k", "v", 0) }()
			eventually(t, "a connection", time.Second, func() bool { return server.open.Load() == 1 })

			start := time.Now()
			must(t, c.Close())
			select {
			case err := <-done:
				if !errors.Is(err, ErrClosed) {
					t.Errorf("call during Close = %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("call survived Close")
			}
			eventually(t, "the connection to close", time.Second, func() bool { return server.open.Load() == 0 })
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Errorf("Close left the call connecting for %v", elapsed)
			}
			waitForGoroutines(t, before+2, 5*time.Second)
		})
	}
}

func TestLazyClientRecovers(t *testing.T) {
	direct, ctx := newTestClient(t)
	for name, broken := range map[string]func(p *proxy){
		"server down": func(p *proxy) { p.on(func([]string) proxyAction { return cutBeforeForward }) },
		"silent server": func(p *proxy) {
			p.on(func([]string) proxyAction { return hangFromHere })
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := startProxy(t, serverAddress(t), nil)
			broken(p)
			c := lazyClient(t, p.url())
			key := testKey(t, "k")
			short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			if _, err := c.Incr(short, key); err == nil {
				t.Fatal("incr succeeded without a server")
			}
			p.on(func([]string) proxyAction { return forwardCommand })
			p.blackhole.Store(false)
			eventually(t, "recovery", 10*time.Second, func() bool { return c.Ping(ctx) == nil })
			got, err := c.Incr(ctx, key)
			expectCount(t, got, err, 1)
			expectValue(t, direct, key, "1", true)
			must(t, direct.Delete(ctx, key))
		})
	}
}

func TestLazyClientFirstUse(t *testing.T) {
	_, ctx := newTestClient(t)
	c := lazyClient(t, "redis://"+serverAddress(t))
	key := testKey(t, "k")
	expectSequence(t, inParallel(t, 50, func() (int64, error) { return c.Incr(ctx, key) }))
	must(t, c.Delete(ctx, key))
}

func TestLazyClientSubscribesOnceTheServerIsUp(t *testing.T) {
	direct, ctx := newTestClient(t)
	p := startProxy(t, serverAddress(t), nil)
	p.on(func([]string) proxyAction { return cutBeforeForward })
	c := lazyClient(t, p.url())
	channel := testKey(t, "ch")
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	messages := newInbox()
	done := make(chan error, 1)
	go func() { done <- c.Subscribe(subCtx, channel, messages.listener()) }()
	time.Sleep(300 * time.Millisecond)
	p.on(func([]string) proxyAction { return forwardCommand })
	messages.waitSubscribed(t)
	must(t, direct.Publish(ctx, channel, "up"))
	messages.expect(t, "up")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription ended with %v", err)
	}
}
