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
	// Abandoned dials live until the dial timeout.
	waitForGoroutines(t, before+2, 15*time.Second)
}
