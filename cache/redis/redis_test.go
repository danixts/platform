package redis

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Integration tests run against a real server:
//
//	docker run -d --name df-test -p 127.0.0.1:6399:6379 ghcr.io/dragonflydb/dragonfly:v2.2.0 --maxmemory=512mb --proactor_threads=2 --dbnum=16
//	PLATFORM_REDIS_TEST_URL=redis://127.0.0.1:6399 PLATFORM_REDIS_TEST_CONTAINER=df-test go test ./cache/redis
//
// The container variable enables the tests that pause and restart the server.
const (
	urlEnv       = "PLATFORM_REDIS_TEST_URL"
	containerEnv = "PLATFORM_REDIS_TEST_CONTAINER"
)

func newTestClient(t *testing.T) (*Client, context.Context) {
	t.Helper()
	url := os.Getenv(urlEnv)
	if url == "" {
		t.Skip(urlEnv + " not set")
	}
	c, err := New(Config{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, context.Background()
}

func testKey(t *testing.T, suffix string) string {
	return "platform-test:" + t.Name() + ":" + strconv.FormatInt(time.Now().UnixNano(), 36) + ":" + suffix
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func docker(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %v: %v: %s", args, err, out)
	}
}

func container(t *testing.T) string {
	t.Helper()
	name := os.Getenv(containerEnv)
	if name == "" {
		t.Skip(containerEnv + " not set")
	}
	return name
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStrings(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	_, found, err := c.Get(ctx, key)
	must(t, err)
	if found {
		t.Fatal("missing key reported as found")
	}
	must(t, c.Ping(ctx))
	must(t, c.Set(ctx, key, "", 0))
	value, found, err := c.Get(ctx, key)
	must(t, err)
	if !found || value != "" {
		t.Fatalf("empty value = %q, %v", value, found)
	}
	exists, err := c.Exists(ctx, key)
	must(t, err)
	if !exists {
		t.Fatal("key does not exist")
	}
	must(t, c.Delete(ctx, key, testKey(t, "other")))
	must(t, c.Delete(ctx))
	if exists, _ := c.Exists(ctx, key); exists {
		t.Fatal("key survived delete")
	}
}

func TestTTL(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	ttl, found, err := c.TTL(ctx, key)
	must(t, err)
	if found || ttl != 0 {
		t.Fatalf("missing key = %v, %v", ttl, found)
	}
	must(t, c.Set(ctx, key, "v", 0))
	ttl, found, err = c.TTL(ctx, key)
	must(t, err)
	if !found || ttl != NoExpiry {
		t.Fatalf("persistent key = %v, %v", ttl, found)
	}
	must(t, c.Expire(ctx, key, time.Minute))
	must(t, c.Set(ctx, key, "v2", KeepTTL))
	ttl, _, err = c.TTL(ctx, key)
	must(t, err)
	if ttl <= 58*time.Second || ttl > time.Minute {
		t.Fatalf("kept ttl = %v", ttl)
	}
	must(t, c.Expire(ctx, key, 1500*time.Millisecond))
	ttl, _, err = c.TTL(ctx, key)
	must(t, err)
	if ttl <= time.Second || ttl > 1500*time.Millisecond {
		t.Fatalf("fractional ttl = %v", ttl)
	}
	must(t, c.Set(ctx, key, "v", 200*time.Millisecond))
	eventually(t, "sub-second expiry", 2*time.Second, func() bool {
		exists, err := c.Exists(ctx, key)
		return err == nil && !exists
	})
}

func TestLockHasOneWinner(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "lock")

	var (
		winners atomic.Int32
		owner   atomic.Value
		wg      sync.WaitGroup
	)
	start := make(chan struct{})
	for i := range 50 {
		wg.Go(func() {
			<-start
			token := strconv.Itoa(i)
			ok, err := c.SetNX(ctx, key, token, time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			if ok {
				winners.Add(1)
				owner.Store(token)
			}
		})
	}
	close(start)
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("winners = %d", winners.Load())
	}

	released, err := c.CompareAndDelete(ctx, key, "wrong")
	must(t, err)
	if released {
		t.Fatal("released with a wrong token")
	}
	if value, _, _ := c.Get(ctx, key); value != owner.Load() {
		t.Fatalf("lock value = %q", value)
	}
	released, err = c.CompareAndDelete(ctx, key, owner.Load().(string))
	must(t, err)
	if !released {
		t.Fatal("owner could not release")
	}
}

func TestLockExpiryFreesIt(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "lock")

	ok, err := c.SetNX(ctx, key, "first", 300*time.Millisecond)
	must(t, err)
	if !ok {
		t.Fatal("first claim failed")
	}
	if ok, _ := c.SetNX(ctx, key, "second", time.Minute); ok {
		t.Fatal("claimed a held lock")
	}
	eventually(t, "lock expiry", 2*time.Second, func() bool {
		ok, err := c.SetNX(ctx, key, "second", time.Minute)
		return err == nil && ok
	})
	released, err := c.CompareAndDelete(ctx, key, "first")
	must(t, err)
	if released {
		t.Fatal("expired owner released the new lock")
	}
}

func TestCountersHashesSetsAndRename(t *testing.T) {
	c, ctx := newTestClient(t)
	counter, hash, moved, set := testKey(t, "counter"), testKey(t, "hash"), testKey(t, "moved"), testKey(t, "set")

	for want := int64(1); want <= 2; want++ {
		got, err := c.Incr(ctx, counter)
		must(t, err)
		if got != want {
			t.Fatalf("incr = %d", got)
		}
	}

	found, err := c.Rename(ctx, hash, moved)
	must(t, err)
	if found {
		t.Fatal("renamed a missing key")
	}
	empty, err := c.HGetAll(ctx, hash)
	must(t, err)
	if len(empty) != 0 {
		t.Fatalf("missing hash = %v", empty)
	}
	_, err = c.HIncrBy(ctx, hash, "a|b", 2)
	must(t, err)
	_, err = c.HIncrBy(ctx, hash, "a|b", 3)
	must(t, err)
	found, err = c.Rename(ctx, hash, moved)
	must(t, err)
	fields, err := c.HGetAll(ctx, moved)
	must(t, err)
	if !found || fields["a|b"] != "5" {
		t.Fatalf("renamed hash = %v, %v", fields, found)
	}

	must(t, c.SAdd(ctx, set, "x", "y"))
	must(t, c.SRem(ctx, set, "y"))
	members, err := c.SMembers(ctx, set)
	must(t, err)
	isMember, err := c.SIsMember(ctx, set, "x")
	must(t, err)
	if !slices.Equal(members, []string{"x"}) || !isMember {
		t.Fatalf("set = %v, %v", members, isMember)
	}
	must(t, c.Delete(ctx, counter, moved, set))
}

func TestEval(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	got, err := c.Eval(ctx, `redis.call('SET', KEYS[1], ARGV[1]) return tonumber(ARGV[2])`, []string{key}, "v", "7")
	must(t, err)
	if got != 7 {
		t.Fatalf("eval = %d", got)
	}
	got, err = c.Eval(ctx, `return 3`, nil)
	must(t, err)
	if got != 3 {
		t.Fatalf("eval without keys = %d", got)
	}
	if _, err := c.Eval(ctx, `return redis.call('NOPE')`, nil); err == nil {
		t.Fatal("script error was swallowed")
	}
	must(t, c.Delete(ctx, key))
}

func TestScanReturnsEveryKeyOnce(t *testing.T) {
	c, ctx := newTestClient(t)
	prefix := testKey(t, "scan:")
	want := make([]string, 1000)
	for i := range want {
		want[i] = prefix + strconv.Itoa(i)
		must(t, c.Set(ctx, want[i], "v", time.Minute))
	}
	got, err := c.Scan(ctx, prefix+"*", 17)
	must(t, err)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("scan returned %d keys, want %d", len(got), len(want))
	}
	none, err := c.Scan(ctx, prefix+"nothing:*", 0)
	must(t, err)
	if len(none) != 0 {
		t.Fatalf("unexpected keys %v", none)
	}
	must(t, c.Delete(ctx, want...))
}

type inbox struct {
	messages   chan string
	subscribed chan struct{}
}

func newInbox() *inbox {
	return &inbox{messages: make(chan string, 100), subscribed: make(chan struct{}, 100)}
}

func (i *inbox) listener() Listener {
	return Listener{
		OnMessage:   func(payload string) { i.messages <- payload },
		OnSubscribe: func() { i.subscribed <- struct{}{} },
	}
}

func (i *inbox) waitSubscribed(t *testing.T) {
	t.Helper()
	select {
	case <-i.subscribed:
	case <-time.After(15 * time.Second):
		t.Fatal("not subscribed")
	}
}

func (i *inbox) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-i.messages:
		if got != want {
			t.Fatalf("message = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("message %q not delivered", want)
	}
}

func subscribers(t *testing.T, c *Client, channel string) int64 {
	t.Helper()
	reply, err := c.underlying.Do(context.Background(), c.underlying.B().PubsubNumsub().Channel(channel).Build()).ToArray()
	must(t, err)
	if len(reply) != 2 {
		t.Fatalf("numsub reply %v", reply)
	}
	count, err := reply[1].AsInt64()
	must(t, err)
	return count
}

func patterns(t *testing.T, c *Client) int64 {
	t.Helper()
	count, err := c.underlying.Do(context.Background(), c.underlying.B().PubsubNumpat().Build()).AsInt64()
	must(t, err)
	return count
}

func TestSubscribeAndCancel(t *testing.T) {
	c, ctx := newTestClient(t)
	channel := testKey(t, "ch")
	before := runtime.NumGoroutine()
	patternsBefore := patterns(t, c)

	subCtx, cancel := context.WithCancel(ctx)
	exact, matched := newInbox(), newInbox()
	done := make(chan error, 2)
	go func() { done <- c.Subscribe(subCtx, channel, exact.listener()) }()
	go func() { done <- c.PSubscribe(subCtx, channel+"*", matched.listener()) }()
	exact.waitSubscribed(t)
	matched.waitSubscribed(t)

	must(t, c.Publish(ctx, channel, "one"))
	exact.expect(t, "one")
	matched.expect(t, "one")

	cancel()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("subscription ended with %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("subscription did not stop")
		}
	}
	eventually(t, "server to drop the subscriptions", 5*time.Second, func() bool {
		return subscribers(t, c, channel) == 0 && patterns(t, c) == patternsBefore
	})
	eventually(t, "goroutines to finish", 10*time.Second, func() bool {
		return runtime.NumGoroutine() <= before+2
	})
}

func TestSlowHandlerDoesNotStallCommands(t *testing.T) {
	c, ctx := newTestClient(t)
	channel := testKey(t, "ch")
	subCtx, cancel := context.WithCancel(ctx)
	release := make(chan struct{})
	ready := newInbox()
	done := make(chan error, 1)
	go func() {
		done <- c.Subscribe(subCtx, channel, Listener{
			OnSubscribe: func() { ready.subscribed <- struct{}{} },
			OnMessage:   func(string) { <-release },
		})
	}()
	ready.waitSubscribed(t)
	for range 200 {
		must(t, c.Publish(ctx, channel, "x"))
	}
	start := time.Now()
	for range 100 {
		must(t, c.Ping(ctx))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("commands took %v", elapsed)
	}
	cancel()
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription ended with %v", err)
	}
}

func TestCloseEndsSubscription(t *testing.T) {
	c, ctx := newTestClient(t)
	ready := newInbox()
	done := make(chan error, 1)
	go func() { done <- c.Subscribe(ctx, testKey(t, "ch"), ready.listener()) }()
	ready.waitSubscribed(t)
	must(t, c.Close())
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("subscription ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("subscription survived Close")
	}
}

func TestNewWithoutServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	address := listener.Addr().String()
	must(t, listener.Close())

	start := time.Now()
	if c, err := New(Config{URL: "redis://" + address}); err == nil {
		_ = c.Close()
		t.Fatal("connected to nothing")
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("New took %v", elapsed)
	}
}

func TestPausedServerFailsInBoundedTime(t *testing.T) {
	c, ctx := newTestClient(t)
	name := container(t)
	docker(t, "pause", name)
	paused := true
	defer func() {
		if paused {
			docker(t, "unpause", name)
		}
	}()

	start := time.Now()
	if _, _, err := c.Get(ctx, "k"); err == nil {
		t.Fatal("get succeeded on a paused server")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("get took %v", elapsed)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := c.SetNX(short, testKey(t, "k"), "v", time.Second); err == nil {
		t.Fatal("setnx succeeded on a paused server")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("setnx ignored the deadline: %v", elapsed)
	}
	docker(t, "unpause", name)
	paused = false
	eventually(t, "recovery", 10*time.Second, func() bool { return c.Ping(ctx) == nil })
}

func TestServerStopAndRestart(t *testing.T) {
	c, ctx := newTestClient(t)
	name := container(t)
	channel := testKey(t, "ch")
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	messages := newInbox()
	done := make(chan error, 1)
	go func() { done <- c.Subscribe(subCtx, channel, messages.listener()) }()
	messages.waitSubscribed(t)

	docker(t, "stop", "-t", "2", name)
	stopped := true
	defer func() {
		if stopped {
			docker(t, "start", name)
		}
	}()
	start := time.Now()
	if _, _, err := c.Get(ctx, "k"); err == nil {
		t.Fatal("get succeeded on a stopped server")
	}
	if _, err := c.SetNX(ctx, testKey(t, "down"), "v", time.Second); err == nil {
		t.Fatal("setnx succeeded on a stopped server")
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("commands took %v on a stopped server", elapsed)
	}
	time.Sleep(3 * time.Second)

	docker(t, "start", name)
	stopped = false
	messages.waitSubscribed(t)
	must(t, c.Publish(ctx, channel, "after"))
	messages.expect(t, "after")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("subscription ended with %v", err)
	}
}

func TestRestartWhileIdle(t *testing.T) {
	c, ctx := newTestClient(t)
	name := container(t)
	for range 8 {
		must(t, c.Ping(ctx))
	}
	docker(t, "restart", "-t", "2", name)
	time.Sleep(2 * time.Second)
	for i := range 4 {
		ok, err := c.SetNX(ctx, testKey(t, strconv.Itoa(i)), "v", time.Second)
		if err != nil || !ok {
			t.Fatalf("setnx %d after restart = %v, %v", i, ok, err)
		}
	}
}
