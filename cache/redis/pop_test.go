package redis

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type popped struct {
	value string
	found bool
	err   error
}

func popAsync(ctx context.Context, c *Client, key string, wait time.Duration) <-chan popped {
	done := make(chan popped, 1)
	go func() {
		value, found, err := c.ListPopWait(ctx, key, wait)
		done <- popped{value, found, err}
	}()
	return done
}

func receivePop(t *testing.T, done <-chan popped, within time.Duration) popped {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(within):
		t.Fatalf("pop did not return within %v", within)
		return popped{}
	}
}

func blockedClients(t *testing.T, p *proxy) *atomic.Int32 {
	t.Helper()
	var sent atomic.Int32
	p.on(func(args []string) proxyAction {
		if args[0] == "BLPOP" {
			sent.Add(1)
		}
		return forwardCommand
	})
	return &sent
}

func proxiedClient(t *testing.T) (*proxy, *Client) {
	t.Helper()
	p := startProxy(t, serverAddress(t), nil)
	c, err := New(Config{URL: p.url()})
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return p, c
}

func expectElementStays(t *testing.T, c *Client, key string) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	must(t, c.ListPush(context.Background(), key, time.Minute, "kept"))
	time.Sleep(200 * time.Millisecond)
	expectList(t, c, key, "kept")
	must(t, c.Delete(context.Background(), key))
}

func TestListPopWait(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")

	must(t, c.ListPush(ctx, key, time.Minute, "a", "", "c"))
	for _, want := range []string{"a", ""} {
		got := receivePop(t, popAsync(ctx, c, key, time.Second), time.Second)
		if got != (popped{want, true, nil}) {
			t.Errorf("pop = %+v, want %q", got, want)
		}
	}
	expectList(t, c, key, "c")
	expectTTL(t, c, key, 58*time.Second, time.Minute)
	must(t, c.Delete(ctx, key))

	done := popAsync(ctx, c, key, 5*time.Second)
	time.Sleep(200 * time.Millisecond)
	must(t, c.ListPush(ctx, key, time.Minute, "late", "next"))
	if got := receivePop(t, done, time.Second); got != (popped{"late", true, nil}) {
		t.Errorf("pop = %+v", got)
	}
	expectList(t, c, key, "next")
	must(t, c.Delete(ctx, key))

	for _, wait := range []time.Duration{time.Nanosecond, 100 * time.Microsecond, 300 * time.Millisecond, 1500 * time.Millisecond} {
		start := time.Now()
		got := receivePop(t, popAsync(ctx, c, key, wait), wait+time.Second)
		if got != (popped{}) {
			t.Errorf("empty list after %v = %+v", wait, got)
		}
		if elapsed := time.Since(start); elapsed < wait {
			t.Errorf("wait %v returned after %v", wait, elapsed)
		}
		expectMissing(t, c, key)
	}

	for _, wait := range []time.Duration{0, -time.Second} {
		got := receivePop(t, popAsync(ctx, c, key, wait), time.Second)
		if got.err == nil || got.found {
			t.Errorf("wait %v = %+v", wait, got)
		}
	}

	must(t, c.Set(ctx, key, "v", 0))
	got := receivePop(t, popAsync(ctx, c, key, time.Second), time.Second)
	expectWrongType(t, got.err)
	if got.found {
		t.Error("found on a wrong type")
	}
	expectValue(t, c, key, "v", true)
	must(t, c.Delete(ctx, key))
}

func TestListPopWaitOutlivesTheCommandTimeout(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")
	done := popAsync(ctx, c, key, commandTimeout+2*time.Second)
	time.Sleep(commandTimeout + 500*time.Millisecond)
	must(t, c.ListPush(ctx, key, time.Minute, "v"))
	if got := receivePop(t, done, time.Second); got != (popped{"v", true, nil}) {
		t.Errorf("pop = %+v", got)
	}
}

func TestListPopWaitLeavesTheElementWhenTheCallerLeaves(t *testing.T) {
	direct, ctx := newTestClient(t)
	warmConnections(t, direct)
	cases := map[string]struct {
		leave func(c *Client, cancel context.CancelFunc)
		ctx   func() (context.Context, context.CancelFunc)
		want  error
	}{
		"cancelled": {
			leave: func(_ *Client, cancel context.CancelFunc) { cancel() },
			ctx:   func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) },
			want:  context.Canceled,
		},
		"deadline": {
			leave: func(*Client, context.CancelFunc) {},
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 400*time.Millisecond)
			},
			want: context.DeadlineExceeded,
		},
		"closed": {
			leave: func(c *Client, _ context.CancelFunc) { _ = c.Close() },
			ctx:   func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) },
			want:  ErrClosed,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p, c := proxiedClient(t)
			sent := blockedClients(t, p)
			before := runtime.NumGoroutine()
			key := testKey(t, "k")
			popCtx, cancel := tc.ctx()
			defer cancel()

			done := popAsync(popCtx, c, key, 30*time.Second)
			eventually(t, "the pop to block", time.Second, func() bool { return sent.Load() == 1 })
			time.Sleep(100 * time.Millisecond)
			start := time.Now()
			tc.leave(c, cancel)
			got := receivePop(t, done, 2*time.Second)
			if !errors.Is(got.err, tc.want) || got.found {
				t.Errorf("pop = %+v, want %v", got, tc.want)
			}
			if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
				t.Errorf("returned after %v", elapsed)
			}
			expectElementStays(t, direct, key)
			if sent.Load() != 1 {
				t.Errorf("sent %d times", sent.Load())
			}
			must(t, c.Close())
			waitForGoroutines(t, before, 5*time.Second)
		})
	}
}

func TestListPopWaitDeliversWhatTheServerAlreadyTook(t *testing.T) {
	direct, ctx := newTestClient(t)
	p, c := proxiedClient(t)
	key := testKey(t, "k")
	var blocked atomic.Bool
	p.on(func(args []string) proxyAction {
		switch {
		case args[0] == "BLPOP":
			blocked.Store(true)
		case args[0] == "CLIENT" && args[1] == "UNBLOCK":
			if err := direct.ListPush(ctx, key, time.Minute, "taken"); err != nil {
				t.Error(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return forwardCommand
	})
	popCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := popAsync(popCtx, c, key, 30*time.Second)
	eventually(t, "the pop to block", time.Second, blocked.Load)
	time.Sleep(100 * time.Millisecond)
	cancel()
	if got := receivePop(t, done, 2*time.Second); got != (popped{"taken", true, nil}) {
		t.Errorf("pop = %+v", got)
	}
	expectMissing(t, direct, key)
}

func TestListPopWaitDoesNotSendForACallerThatLeftWhileConnecting(t *testing.T) {
	direct, ctx := newTestClient(t)
	p := startProxy(t, serverAddress(t), nil)
	var sent atomic.Int32
	p.on(func(args []string) proxyAction {
		switch args[0] {
		case "HELLO":
			time.Sleep(500 * time.Millisecond)
		case "BLPOP":
			sent.Add(1)
		}
		return forwardCommand
	})
	for name, leave := range map[string]func(c *Client, cancel context.CancelFunc){
		"cancelled": func(_ *Client, cancel context.CancelFunc) { cancel() },
		"closed":    func(c *Client, _ context.CancelFunc) { _ = c.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			c := lazyClient(t, p.url())
			key := testKey(t, "k")
			must(t, direct.ListPush(ctx, key, time.Minute, "kept"))
			popCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := popAsync(popCtx, c, key, 10*time.Second)
			time.Sleep(150 * time.Millisecond)
			start := time.Now()
			leave(c, cancel)
			if got := receivePop(t, done, 2*time.Second); got.err == nil || got.found {
				t.Errorf("pop = %+v", got)
			}
			if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
				t.Errorf("returned after %v", elapsed)
			}
			time.Sleep(700 * time.Millisecond)
			expectList(t, direct, key, "kept")
			if sent.Load() != 0 {
				t.Errorf("sent %d times", sent.Load())
			}
			must(t, direct.Delete(ctx, key))
		})
	}
}

func TestListPopWaitDoesNotHoldUpOtherCommands(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")
	popCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	waiting := make([]<-chan popped, 50)
	for i := range waiting {
		waiting[i] = popAsync(popCtx, c, testKey(t, strconv.Itoa(i)), 30*time.Second)
	}
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	for range 200 {
		must(t, c.Set(ctx, key, "v", time.Minute))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("commands took %v", elapsed)
	}
	start = time.Now()
	cancel()
	for _, done := range waiting {
		if got := receivePop(t, done, 3*time.Second); !errors.Is(got.err, context.Canceled) {
			t.Errorf("pop = %+v", got)
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("waiters took %v to leave", elapsed)
	}
	must(t, c.Delete(ctx, key))
}

func TestListPopWaitHandsEachElementToOneCaller(t *testing.T) {
	c, ctx := newTestClient(t)
	key := testKey(t, "k")
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		all []string
	)
	for range 40 {
		wg.Go(func() {
			value, found, err := c.ListPopWait(ctx, key, 10*time.Second)
			if err != nil || !found {
				t.Errorf("pop = %q, %v, %v", value, found, err)
			}
			mu.Lock()
			defer mu.Unlock()
			all = append(all, value)
		})
	}
	for i := range 40 {
		must(t, c.ListPush(ctx, key, time.Minute, strconv.Itoa(i)))
	}
	wg.Wait()
	slices.Sort(all)
	if len(slices.Compact(all)) != 40 {
		t.Errorf("popped %q", all)
	}
}

func TestListPopWaitReusesItsConnection(t *testing.T) {
	p, c := proxiedClient(t)
	warmConnections(t, c)
	key := testKey(t, "k")
	ctx := context.Background()
	must(t, c.ListPush(ctx, key, time.Minute, strings.Split(strings.Repeat("v ", 19)+"v", " ")...))
	warmConnections(t, c)
	before := p.accepted.Load()
	for range 20 {
		_, found, err := c.ListPopWait(ctx, key, time.Second)
		must(t, err)
		if !found {
			t.Fatal("not found")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := p.accepted.Load() - before; got != 1 {
		t.Errorf("20 pops opened %d connections", got)
	}
}

func TestListPopWaitOnASilentServer(t *testing.T) {
	p, c := proxiedClient(t)
	p.on(func(args []string) proxyAction {
		if args[0] == "BLPOP" {
			return hangFromHere
		}
		return forwardCommand
	})
	start := time.Now()
	got := receivePop(t, popAsync(context.Background(), c, testKey(t, "k"), time.Second), 5*time.Second)
	if !errors.Is(got.err, context.DeadlineExceeded) || got.found {
		t.Errorf("pop = %+v", got)
	}
	if elapsed := time.Since(start); elapsed < time.Second+popMargin || elapsed > time.Second+popMargin+time.Second {
		t.Errorf("gave up after %v", elapsed)
	}
}

func TestListPopWaitRetriesOnlyBeforeSending(t *testing.T) {
	p, c := proxiedClient(t)
	ctx := context.Background()
	key := testKey(t, "k")
	must(t, c.ListPush(ctx, key, time.Minute, "a", "b"))
	var identified, sent atomic.Int32
	p.on(func(args []string) proxyAction {
		switch {
		case args[0] == "BLPOP":
			sent.Add(1)
		case args[0] == "CLIENT" && args[1] == "ID" && identified.Add(1) == 1:
			return cutBeforeForward
		}
		return forwardCommand
	})
	got := receivePop(t, popAsync(ctx, c, key, time.Second), 3*time.Second)
	if got != (popped{"a", true, nil}) || sent.Load() != 1 {
		t.Errorf("pop = %+v, sent %d times", got, sent.Load())
	}
	expectList(t, c, key, "b")
	must(t, c.Delete(ctx, key))
}

func TestListPopWaitWithoutServer(t *testing.T) {
	c := lazyClient(t, "redis://"+refusedAddress(t))
	start := time.Now()
	got := receivePop(t, popAsync(context.Background(), c, "k", time.Minute), 10*time.Second)
	if got.err == nil || got.found {
		t.Errorf("pop = %+v", got)
	}
	if elapsed := time.Since(start); elapsed > outageGrace+time.Second {
		t.Errorf("gave up after %v", elapsed)
	}
}

func TestListPopWaitCountsTheTimeSpentConnecting(t *testing.T) {
	p := startProxy(t, serverAddress(t), nil)
	p.on(func(args []string) proxyAction {
		if args[0] == "HELLO" {
			time.Sleep(700 * time.Millisecond)
		}
		return forwardCommand
	})
	c := lazyClient(t, p.url())
	start := time.Now()
	got := receivePop(t, popAsync(context.Background(), c, testKey(t, "k"), time.Second), 5*time.Second)
	if got != (popped{}) {
		t.Errorf("pop = %+v, want nothing found", got)
	}
	if elapsed := time.Since(start); elapsed > 1600*time.Millisecond {
		t.Errorf("returned after %v", elapsed)
	}
}

func TestListPopWaitRefused(t *testing.T) {
	expectRefused(t, map[string]func(ctx context.Context, c *Client, key string) error{
		"ListPopWait": func(ctx context.Context, c *Client, key string) error {
			_, _, err := c.ListPopWait(ctx, key, time.Second)
			return err
		},
	})
}

func TestListPopWaitRunsAtMostOnce(t *testing.T) {
	runFaultCases(t, []faultCase{{
		name:    "ListPopWait",
		command: "BLPOP",
		setup: func(ctx context.Context, c *Client, key string) error {
			return c.ListPush(ctx, key, time.Minute, "a", "b")
		},
		run: func(ctx context.Context, c *Client, key string) error {
			value, found, err := c.ListPopWait(ctx, key, time.Second)
			if found || value != "" {
				t.Error("reported an element despite the lost reply")
			}
			return err
		},
		verify: func(t *testing.T, c *Client, key string, executed bool) {
			if executed {
				expectList(t, c, key, "b")
			} else {
				expectList(t, c, key, "a", "b")
			}
		},
	}})
}

func TestListPopWaitAcceptsAnyLongWait(t *testing.T) {
	c, ctx := newTestClient(t)
	for _, wait := range []time.Duration{math.MaxInt64, 100 * 365 * 24 * time.Hour} {
		key := testKey(t, "k")
		time.AfterFunc(300*time.Millisecond, func() { _ = c.ListPush(ctx, key, time.Minute, "v") })
		value, found, err := c.ListPopWait(ctx, key, wait)
		if err != nil || !found || value != "v" {
			t.Fatalf("wait %v = %q, %v, %v", wait, value, found, err)
		}
	}
}
