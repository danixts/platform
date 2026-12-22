package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	outageGrace      = 2 * time.Second
	outageRetryDelay = 50 * time.Millisecond
	handshakeTimeout = time.Second
)

type unsentError struct{ cause error }

func (e *unsentError) Error() string { return e.cause.Error() }

func (e *unsentError) Unwrap() error { return e.cause }

type greetedConn struct {
	net.Conn
	opened  time.Time
	greeted atomic.Bool
	detach  func() bool
}

func (c *greetedConn) SetDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !c.greeted.Load() {
		deadline = c.opened.Add(handshakeTimeout)
	}
	return c.Conn.SetDeadline(deadline)
}

func (c *greetedConn) Read(buffer []byte) (int, error) {
	n, err := c.Conn.Read(buffer)
	if n > 0 {
		if c.greeted.CompareAndSwap(false, true) {
			c.detach()
		}
	}
	return n, c.mark(err)
}

func (c *greetedConn) Close() error {
	c.detach()
	return c.Conn.Close()
}

func (c *greetedConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	return n, c.mark(err)
}

func (c *greetedConn) mark(err error) error {
	if err == nil || c.greeted.Load() {
		return err
	}
	return &unsentError{err}
}

type dialFunc = func(context.Context, string, *net.Dialer, *tls.Config) (net.Conn, error)

func dialGreeted(lifetime context.Context, custom dialFunc) dialFunc {
	return func(ctx context.Context, address string, dialer *net.Dialer, config *tls.Config) (conn net.Conn, err error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialer.Timeout)
		defer cancel()
		defer context.AfterFunc(lifetime, cancel)()
		switch {
		case custom != nil:
			conn, err = custom(ctx, address, dialer, config)
		case config != nil:
			conn, err = (&tls.Dialer{NetDialer: dialer, Config: config}).DialContext(ctx, "tcp", address)
		default:
			conn, err = dialer.DialContext(ctx, "tcp", address)
		}
		if err != nil {
			return nil, &unsentError{err}
		}
		abandon := context.AfterFunc(lifetime, func() { _ = conn.Close() })
		return &greetedConn{Conn: conn, opened: time.Now(), detach: abandon}, nil
	}
}

func neverRan(ctx context.Context, cmd valkey.Completed, err error) bool {
	if err == nil {
		return false
	}
	if reply, ok := valkey.IsValkeyErr(err); ok {
		return reply.IsLoading() && cmd.Commands()[0] != "EVAL"
	}
	return unavailable(ctx, err)
}

func foreignContextError(ctx context.Context, err error) bool {
	return ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
}

func unavailable(ctx context.Context, err error) bool {
	_, unsent := errors.AsType[*unsentError](err)
	return unsent || foreignContextError(ctx, err)
}

type outage struct {
	active atomic.Bool
	mu     sync.Mutex
	began  time.Time
	last   time.Time
}

func (o *outage) over() {
	if o.active.Load() {
		o.active.Store(false)
	}
}

func (o *outage) lasted() time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if !o.active.Swap(true) || now.Sub(o.last) > outageGrace {
		o.began = now
	}
	o.last = now
	return now.Sub(o.began)
}

func (o *outage) wait(ctx context.Context) bool {
	if o.lasted() >= outageGrace {
		return false
	}
	timer := time.NewTimer(outageRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
