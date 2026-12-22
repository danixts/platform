package redis

import (
	"context"
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func failingNew(t *testing.T, url string) time.Duration {
	t.Helper()
	start := time.Now()
	c, err := New(Config{URL: url, PingTimeout: 500 * time.Millisecond})
	elapsed := time.Since(start)
	if err == nil {
		_ = c.Close()
		t.Fatal("New succeeded against an unusable server")
	}
	return elapsed
}

func TestNewHonoursPingTimeoutOnBlackHole(t *testing.T) {
	server := startProxy(t, "", nil)
	elapsed := failingNew(t, server.url())
	t.Logf("New returned in %v", elapsed)
	if elapsed >= time.Second {
		t.Fatalf("New took %v with a 500ms ping timeout", elapsed)
	}
}

func TestNewHonoursPingTimeoutWhenOnlyPingHangs(t *testing.T) {
	server := startProxy(t, serverAddress(t), nil)
	server.on(func(args []string) proxyAction {
		if args[0] == "PING" {
			return hangFromHere
		}
		return forwardCommand
	})
	elapsed := failingNew(t, server.url())
	t.Logf("New returned in %v", elapsed)
	if elapsed >= time.Second {
		t.Fatalf("New took %v with a 500ms ping timeout", elapsed)
	}
}

// Abandoned dials live until the dial timeout, hence the long drain.
func TestFailedNewLeaksNothing(t *testing.T) {
	server := startProxy(t, "", nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	refused := "redis://" + listener.Addr().String()
	must(t, listener.Close())

	before := runtime.NumGoroutine()
	for range 10 {
		failingNew(t, server.url())
		failingNew(t, refused)
	}
	waitForGoroutines(t, before+2, 15*time.Second)
}

func TestNewClosesClientThatConnectsLate(t *testing.T) {
	server := startProxy(t, serverAddress(t), nil)
	server.on(func(args []string) proxyAction {
		if args[0] == "HELLO" {
			time.Sleep(time.Second)
		}
		return forwardCommand
	})
	before := runtime.NumGoroutine()

	elapsed := failingNew(t, server.url())
	t.Logf("New returned in %v", elapsed)
	if elapsed >= time.Second {
		t.Fatalf("New took %v with a 500ms ping timeout", elapsed)
	}
	waitForGoroutines(t, before+2, 10*time.Second)
}

func TestConnectionCountIgnoresGOMAXPROCS(t *testing.T) {
	server := startProxy(t, serverAddress(t), nil)
	previous := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })

	c, err := New(Config{URL: server.url()})
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	for i := range 200 {
		must(t, c.Set(context.Background(), testKey(t, strconv.Itoa(i)), "v", time.Minute))
	}
	if got := server.accepted.Load(); got != 4 {
		t.Fatalf("connections with GOMAXPROCS=1 = %d, want 4", got)
	}
}
