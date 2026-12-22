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
)

// unsentError marks a connection that failed before the server said a word, so
// no command can have reached it and repeating one is safe.
type unsentError struct{ cause error }

func (e *unsentError) Error() string { return e.cause.Error() }

func (e *unsentError) Unwrap() error { return e.cause }

// greetedConn tells a failed handshake from a connection lost in use.
type greetedConn struct {
	net.Conn
	greeted atomic.Bool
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
		return &greetedConn{Conn: conn}, nil
	}
}

// neverRan reports that the server did not execute the command: it was never
// sent, or it was refused because the dataset is still loading.
func neverRan(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*unsentError](err); ok {
		return true
	}
	reply, ok := valkey.IsValkeyErr(err)
	return ok && reply.IsLoading()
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
