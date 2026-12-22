package redis

import (
	"context"
	"errors"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	minResubscribeDelay = 100 * time.Millisecond
	maxResubscribeDelay = 2 * time.Second
)

// ErrClosed is returned by a subscription whose client was closed.
var ErrClosed = errors.New("platform/cache/redis: client closed")

// Listener receives the events of one subscription. Only OnMessage is required.
// OnSubscribe runs after every successful subscription, including the ones that
// follow a reconnection, and must not block.
type Listener struct {
	OnMessage   func(payload string)
	OnSubscribe func()
	OnError     func(err error)
}

func (c *Client) Publish(ctx context.Context, channel, payload string) error {
	return c.do(ctx, c.underlying.B().Publish().Channel(channel).Message(payload).Build()).Error()
}

// Subscribe delivers the messages of channel until ctx ends or the client is
// closed, resubscribing after a lost connection. It blocks, and messages
// published while disconnected are lost.
func (c *Client) Subscribe(ctx context.Context, channel string, listener Listener) error {
	return c.listen(ctx, listener, func() valkey.Completed {
		return c.underlying.B().Subscribe().Channel(channel).Build()
	})
}

// PSubscribe is Subscribe for every channel matching pattern.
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

// Each subscription owns a connection: a slow handler then cannot stall the
// commands, and closing it drops the subscription on the server.
func (c *Client) receive(ctx context.Context, cmd valkey.Completed, listener Listener, subscribed func()) error {
	dedicated, _ := c.underlying.Dedicate()
	defer dedicated.Close()

	confirmed := make(chan struct{}, 1)
	hookCtx := valkey.WithOnSubscriptionHook(ctx, func(event valkey.PubSubSubscription) {
		if event.Kind != "subscribe" && event.Kind != "psubscribe" {
			return
		}
		select {
		case confirmed <- struct{}{}:
		default:
		}
		if listener.OnSubscribe != nil {
			listener.OnSubscribe()
		}
	})
	err := dedicated.Receive(hookCtx, cmd, func(message valkey.PubSubMessage) {
		listener.OnMessage(message.Message)
	})
	select {
	case <-confirmed:
		subscribed()
	default:
	}
	return err
}
