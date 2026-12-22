package redis

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	minResubscribeDelay = 100 * time.Millisecond
	maxResubscribeDelay = 2 * time.Second
	listenerBuffer      = 4096
	closeGrace          = 500 * time.Millisecond
)

var ErrClosed = errors.New("platform/cache/redis: client closed")

var ErrSlowListener = errors.New("platform/cache/redis: slow listener, messages dropped")

type Listener struct {
	OnMessage   func(payload string)
	OnSubscribe func()
	OnError     func(err error)
}

func (c *Client) Publish(ctx context.Context, channel, payload string) error {
	return c.do(ctx, c.underlying.B().Publish().Channel(channel).Message(payload).Build()).Error()
}

func (c *Client) Subscribe(ctx context.Context, channel string, listener Listener) error {
	return c.listen(ctx, listener, func() valkey.Completed {
		return c.underlying.B().Subscribe().Channel(channel).Build()
	})
}

func (c *Client) PSubscribe(ctx context.Context, pattern string, listener Listener) error {
	return c.listen(ctx, listener, func() valkey.Completed {
		return c.underlying.B().Psubscribe().Pattern(pattern).Build()
	})
}

func (c *Client) listen(ctx context.Context, listener Listener, command func() valkey.Completed) error {
	listenCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.lifetime, cancel)
	defer stop()

	delay := minResubscribeDelay
	for {
		err := c.receive(listenCtx, command(), listener, func() { delay = minResubscribeDelay })
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case c.lifetime.Err() != nil:
			return ErrClosed
		}
		if err != nil && listener.OnError != nil {
			listener.OnError(err)
		}
		select {
		case <-listenCtx.Done():
		case <-time.After(delay):
		}
		delay = min(delay*2, maxResubscribeDelay)
	}
}

func (c *Client) receive(ctx context.Context, cmd valkey.Completed, listener Listener, subscribed func()) error {
	queue := startDelivery(listener, func() bool { return ctx.Err() != nil || c.lifetime.Err() != nil })
	defer queue.close()

	confirmed := make(chan struct{}, 1)
	hookCtx := valkey.WithOnSubscriptionHook(ctx, func(event valkey.PubSubSubscription) {
		if event.Kind != "subscribe" && event.Kind != "psubscribe" {
			return
		}
		select {
		case confirmed <- struct{}{}:
		default:
		}
		queue.push(delivered{subscribed: true})
	})

	received := make(chan error, 1)
	released := make(chan struct{})
	go func() {
		defer close(released)
		dedicated, _ := c.underlying.Dedicate()
		defer dedicated.Close()
		received <- dedicated.Receive(hookCtx, cmd, func(message valkey.PubSubMessage) {
			queue.push(delivered{payload: message.Message})
		})
	}()

	select {
	case <-released:
	case <-ctx.Done():
		select {
		case <-released:
		case <-time.After(closeGrace):
		}
	}
	var err error
	select {
	case err = <-received:
	default:
		err = ctx.Err()
	}
	select {
	case <-confirmed:
		subscribed()
	default:
	}
	return err
}

type delivered struct {
	payload    string
	subscribed bool
}

type delivery struct {
	listener    Listener
	stopped     func() bool
	events      chan delivered
	overflow    chan struct{}
	overflowing atomic.Bool
	closed      chan struct{}
	workers     sync.WaitGroup
}

func startDelivery(listener Listener, stopped func() bool) *delivery {
	d := &delivery{
		listener: listener,
		stopped:  stopped,
		events:   make(chan delivered, listenerBuffer),
		overflow: make(chan struct{}, 1),
		closed:   make(chan struct{}),
	}
	d.workers.Go(d.run)
	d.workers.Go(d.report)
	return d
}

func (d *delivery) push(event delivered) {
	select {
	case d.events <- event:
	default:
		if d.overflowing.CompareAndSwap(false, true) {
			select {
			case d.overflow <- struct{}{}:
			default:
			}
		}
	}
}

func (d *delivery) close() {
	close(d.closed)
	d.workers.Wait()
}

func (d *delivery) run() {
	for {
		select {
		case event := <-d.events:
			d.handle(event)
		case <-d.closed:
			for {
				select {
				case event := <-d.events:
					d.handle(event)
				default:
					return
				}
			}
		}
	}
}

func (d *delivery) handle(event delivered) {
	if d.stopped() {
		return
	}
	switch {
	case !event.subscribed:
		d.listener.OnMessage(event.payload)
	case d.listener.OnSubscribe != nil:
		d.listener.OnSubscribe()
	}
	if len(d.events) == 0 {
		d.overflowing.Store(false)
	}
}

func (d *delivery) report() {
	notify := func() {
		if d.listener.OnError != nil && !d.stopped() {
			d.listener.OnError(ErrSlowListener)
		}
	}
	for {
		select {
		case <-d.overflow:
			notify()
		case <-d.closed:
			select {
			case <-d.overflow:
				notify()
			default:
			}
			return
		}
	}
}
