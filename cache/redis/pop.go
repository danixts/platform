package redis

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

const (
	popMargin    = 500 * time.Millisecond
	unblockPause = 10 * time.Millisecond
	maxPopWait   = 24 * time.Hour
)

type popConn struct {
	id    int64
	close func()
}

func (c *Client) ListPopWait(ctx context.Context, key string, wait time.Duration) (value string, found bool, err error) {
	if err := positive("wait", wait); err != nil {
		return "", false, err
	}
	c.pops.RLock()
	defer c.pops.RUnlock()
	if c.lifetime.Err() != nil {
		return "", false, ErrClosed
	}
	until := time.Now().Add(min(wait, maxPopWait))
	ctx, cancel := context.WithDeadline(ctx, until.Add(popMargin))
	defer cancel()

	blpop := func() valkey.Completed {
		remaining := max(time.Until(until)+time.Millisecond-1, time.Millisecond).Truncate(time.Millisecond)
		return c.underlying.B().Blpop().Key(key).Timeout(remaining.Seconds()).Build()
	}
	popped, err := c.run(ctx, blpop(), func(ctx context.Context, _ valkey.Completed) valkey.ValkeyResult {
		return c.popAttempt(ctx, blpop)
	}).AsStrSlice()
	if valkey.IsValkeyNil(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return popped[1], true, nil
}

func (c *Client) popAttempt(ctx context.Context, blpop func() valkey.Completed) valkey.ValkeyResult {
	if ctx.Err() != nil || c.lifetime.Err() != nil {
		return c.abandoned(ctx)
	}
	var claimed, interrupted atomic.Bool
	blocking := make(chan popConn, 1)
	result := make(chan valkey.ValkeyResult, 1)
	settled := make(chan struct{})
	defer close(settled)

	go func() {
		dedicated, release := c.underlying.Dedicate()
		defer release()
		identifying, cancel := context.WithTimeout(ctx, commandTimeout)
		id, err := dedicated.Do(identifying, dedicated.B().ClientId().Build()).AsInt64()
		cancel()
		switch {
		case ctx.Err() != nil || c.lifetime.Err() != nil:
			result <- c.abandoned(ctx)
		case err != nil:
			result <- notSent(err)
		case claimed.CompareAndSwap(false, true):
			blocking <- popConn{id: id, close: dedicated.Close}
			result <- dedicated.Do(context.Background(), blpop())
			<-settled
			if interrupted.Load() {
				dedicated.Close()
			}
		}
	}()

	select {
	case reply := <-result:
		return reply
	case <-ctx.Done():
	case <-c.lifetime.Done():
	}
	if claimed.CompareAndSwap(false, true) {
		return c.abandoned(ctx)
	}
	interrupted.Store(true)
	return c.interrupt(ctx, <-blocking, result)
}

func (c *Client) interrupt(ctx context.Context, conn popConn, result <-chan valkey.ValkeyResult) valkey.ValkeyResult {
	reply, answered := c.unblock(conn.id, result)
	if !answered {
		go conn.close()
		select {
		case reply = <-result:
			answered = true
		case <-time.After(closeGrace):
		}
	}
	if answered {
		if _, err := reply.ToArray(); err == nil {
			return reply
		}
	}
	return c.abandoned(ctx)
}

func (c *Client) unblock(id int64, result <-chan valkey.ValkeyResult) (valkey.ValkeyResult, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), closeGrace)
	defer cancel()
	cmd := c.underlying.B().ClientUnblock().ClientId(id).Build().Pin()
	for {
		released, err := c.run(ctx, cmd, c.attempt).AsInt64()
		if err != nil {
			select {
			case reply := <-result:
				return reply, true
			default:
				return valkey.ValkeyResult{}, false
			}
		}
		var again <-chan time.Time
		if released == 0 {
			again = time.After(unblockPause)
		}
		select {
		case reply := <-result:
			return reply, true
		case <-ctx.Done():
			return valkey.ValkeyResult{}, false
		case <-again:
		}
	}
}

func (c *Client) abandoned(ctx context.Context) valkey.ValkeyResult {
	if err := ctx.Err(); err != nil {
		return valkey.NewErrorResult(err)
	}
	return valkey.NewErrorResult(ErrClosed)
}

func notSent(err error) valkey.ValkeyResult {
	if _, ok := valkey.IsValkeyErr(err); ok {
		return valkey.NewErrorResult(err)
	}
	return valkey.NewErrorResult(&unsentError{err})
}
