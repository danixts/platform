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
	// Outages shorter than this stay hidden from callers.
	outageGrace      = 2 * time.Second
	outageRetryDelay = 50 * time.Millisecond
	// Short enough to try a second connection within one command timeout.
	handshakeTimeout = time.Second
)

// unsentError marks a connection that failed before the server said a word, so
// no command can have reached it and repeating one is safe.
type unsentError struct{ cause error }

func (e *unsentError) Error() string { return e.cause.Error() }

func (e *unsentError) Unwrap() error { return e.cause }

// greetedConn tells a failed handshake from a connection lost in use.
type greetedConn struct {
	net.Conn
	opened  time.Time
	greeted atomic.Bool
}

// SetDeadline ignores the deadline of the caller that happens to open the
// connection, because every other caller waits for the same handshake.
func (c *greetedConn) SetDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !c.greeted.Load() {
		deadline = c.opened.Add(handshakeTimeout)
	}
	return c.Conn.SetDeadline(deadline)
}

func (c *greetedConn) Read(buffer []byte) (int, error) {
	n, err := c.Conn.Read(buffer)
	if n > 0 {
		c.greeted.Store(true)
	}
	return n, c.mark(err)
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

func dialGreeted(custom dialFunc) dialFunc {
	return func(ctx context.Context, address string, dialer *net.Dialer, config *tls.Config) (conn net.Conn, err error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialer.Timeout)
		defer cancel()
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
		return &greetedConn{Conn: conn, opened: time.Now()}, nil
	}
}

// neverRan reports that the server did not execute cmd: it was never sent, or it
// was refused because the dataset is still loading. A script can return that
// same text after writing, so its reply proves nothing.
func neverRan(ctx context.Context, cmd valkey.Completed, err error) bool {
	if err == nil {
		return false
	}
	if reply, ok := valkey.IsValkeyErr(err); ok {
		return reply.IsLoading() && cmd.Commands()[0] != "EVAL"
	}
	return unavailable(ctx, err)
}

// foreignContextError spots a context error while ctx is alive. The library
// only produces it when the handshake led by another caller timed out, because
// AlwaysPipelining leaves the handshake as the one synchronous exchange.
func foreignContextError(ctx context.Context, err error) bool {
	return ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
}

// unavailable reports that a connection could not be opened.
func unavailable(ctx context.Context, err error) bool {
	_, unsent := errors.AsType[*unsentError](err)
	return unsent || foreignContextError(ctx, err)
}

// outage is shared by every call of a client, so a long one costs the grace
// period once instead of once per call.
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

// lasted returns the age of the current outage. A failure long after the
// previous one starts a new outage.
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

// wait pauses before another attempt and reports false when it is time to give up.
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
