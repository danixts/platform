package redis

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSubscribeCancelOnBlackHole(t *testing.T) {
	for name, hangBeforeSubscribe := range map[string]bool{"while connecting": true, "while subscribed": false} {
		t.Run(name, func(t *testing.T) {
			server := startProxy(t, serverAddress(t), nil)
			c, err := New(Config{URL: server.url()})
			must(t, err)
			t.Cleanup(func() { _ = c.Close() })

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready := newInbox()
			done := make(chan error, 1)
			baseline := runtime.NumGoroutine()
			if hangBeforeSubscribe {
				server.blackhole.Store(true)
			}
			go func() { done <- c.Subscribe(ctx, testKey(t, "ch"), ready.listener()) }()
			if hangBeforeSubscribe {
				time.Sleep(200 * time.Millisecond)
			} else {
				ready.waitSubscribed(t)
				server.blackhole.Store(true)
			}

			start := time.Now()
			cancel()
			select {
			case err := <-done:
				t.Logf("Subscribe returned %v after cancel", time.Since(start))
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("subscription ended with %v", err)
				}
				if elapsed := time.Since(start); elapsed >= time.Second {
					t.Fatalf("cancel took %v", elapsed)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Subscribe ignored cancel")
			}
			waitForGoroutines(t, baseline+2, 10*time.Second)
		})
	}
}

type slowSubscriber struct {
	release    chan struct{}
	started    chan struct{}
	subscribed atomic.Int32
	overflows  atomic.Int32
	cancel     context.CancelFunc
	done       chan error

	mu       sync.Mutex
	received []string
}

// The handler blocks on the "block" payload until release receives a value.
func startSlowSubscriber(t *testing.T, c *Client, channel string) *slowSubscriber {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &slowSubscriber{
		release: make(chan struct{}),
		started: make(chan struct{}, 8),
		cancel:  cancel,
		done:    make(chan error, 1),
	}
	ready := make(chan struct{}, 8)
	go func() {
		s.done <- c.Subscribe(ctx, channel, Listener{
			OnSubscribe: func() {
				s.subscribed.Add(1)
				ready <- struct{}{}
			},
			OnMessage: func(payload string) {
				if payload == "block" {
					s.started <- struct{}{}
					<-s.release
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				s.received = append(s.received, payload)
			},
			OnError: func(err error) {
				t.Logf("OnError: %v", err)
				if errors.Is(err, ErrSlowListener) {
					s.overflows.Add(1)
				}
			},
		})
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("not subscribed")
	}
	return s
}

func (s *slowSubscriber) messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.received)
}

func publishNumbered(t *testing.T, c *Client, channel string, from, to int) (sent []string) {
	t.Helper()
	for i := from; i < to; i++ {
		must(t, c.Publish(context.Background(), channel, strconv.Itoa(i)))
		sent = append(sent, strconv.Itoa(i))
	}
	return sent
}

func TestBlockedHandlerKeepsSubscription(t *testing.T) {
	c, ctx := newTestClient(t)
	channel := testKey(t, "ch")
	s := startSlowSubscriber(t, c, channel)

	must(t, c.Publish(ctx, channel, "block"))
	<-s.started
	start := time.Now()
	want := append([]string{"block"}, publishNumbered(t, c, channel, 0, 200)...)
	time.Sleep(time.Until(start.Add(8 * time.Second)))
	s.release <- struct{}{}

	deadline := time.Now().Add(3 * time.Second)
	for len(s.messages()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	got := s.messages()
	t.Logf("received %d of %d, subscriptions %d", len(got), len(want), s.subscribed.Load())
	if !slices.Equal(got, want) {
		t.Errorf("received %d messages, want %d in order", len(got), len(want))
	}
	if n := s.subscribed.Load(); n != 1 {
		t.Errorf("OnSubscribe fired %d times", n)
	}
}

func TestSlowListenerOverflow(t *testing.T) {
	const buffered, excess = 4096, 500
	c, ctx := newTestClient(t)
	channel := testKey(t, "ch")
	s := startSlowSubscriber(t, c, channel)

	var want []string
	for episode := range 2 {
		must(t, c.Publish(ctx, channel, "block"))
		<-s.started
		sent := publishNumbered(t, c, channel, 0, buffered+excess)
		want = append(append(want, "block"), sent[:buffered]...)
		eventually(t, "overflow report", 5*time.Second, func() bool { return s.overflows.Load() > int32(episode) })
		time.Sleep(300 * time.Millisecond)
		s.release <- struct{}{}
		eventually(t, "queued messages", 5*time.Second, func() bool { return len(s.messages()) >= len(want) })
	}
	time.Sleep(200 * time.Millisecond)
	if got := s.messages(); !slices.Equal(got, want) {
		t.Errorf("received %d messages, want the first %d of each episode", len(got), len(want))
	}
	if n := s.overflows.Load(); n != 2 {
		t.Errorf("overflow reported %d times over 2 episodes", n)
	}
}

func TestNoCallbackAfterSubscribeReturns(t *testing.T) {
	c, ctx := newTestClient(t)
	channel := testKey(t, "ch")
	s := startSlowSubscriber(t, c, channel)

	must(t, c.Publish(ctx, channel, "block"))
	<-s.started
	publishNumbered(t, c, channel, 0, 100)
	time.Sleep(200 * time.Millisecond)
	s.cancel()
	select {
	case err := <-s.done:
		t.Fatalf("Subscribe returned %v while OnMessage was running", err)
	case <-time.After(300 * time.Millisecond):
	}
	s.release <- struct{}{}
	select {
	case err := <-s.done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("subscription ended with %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Subscribe did not return")
	}
	delivered := len(s.messages())
	time.Sleep(200 * time.Millisecond)
	if n := len(s.messages()); delivered != 1 || n != 1 {
		t.Fatalf("delivered %d then %d messages, want only the running one", delivered, n)
	}
}
