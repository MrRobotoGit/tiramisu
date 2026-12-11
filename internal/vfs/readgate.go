package vfs

import (
	"context"
	"sync/atomic"
	"syscall"
	"time"
)

// ReadGate tracks in-flight FUSE reads so shutdown can end them before os.Exit.
// A read still blocked when the process exits hangs forever if it came from this
// process (the player API reads through its own mount), leaving it a zombie.
var ReadGate = NewGate()

type Gate struct {
	ctx      context.Context
	cancel   context.CancelFunc
	inflight atomic.Int64
}

func NewGate() *Gate {
	ctx, cancel := context.WithCancel(context.Background())
	return &Gate{ctx: ctx, cancel: cancel}
}

// Enter returns parent, also cancelled once Drain starts; call done when the read returns.
func (g *Gate) Enter(parent context.Context) (ctx context.Context, done func()) {
	g.inflight.Add(1)
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(g.ctx, cancel)
	if g.ctx.Err() != nil {
		cancel() // AfterFunc on an ended context fires asynchronously
	}
	return ctx, func() {
		stop()
		cancel()
		g.inflight.Add(-1)
	}
}

// Errno turns a cancelled read's EINTR into EIO once Drain has started: Go retries
// EINTR, so a reader in this process would loop on the closed gate until exit.
func (g *Gate) Errno(e syscall.Errno) syscall.Errno {
	if e == syscall.EINTR && g.ctx.Err() != nil {
		return syscall.EIO
	}
	return e
}

// drainQuiet is how long no read may be in flight before Drain returns: a read already
// issued may not have reached its handler yet.
const drainQuiet = 100 * time.Millisecond

// Drain cancels every read, present and future, and waits up to timeout for the
// in-flight ones to return. It reports how many were still running.
func (g *Gate) Drain(timeout time.Duration, logf func(string, ...any)) int64 {
	g.cancel()
	deadline := time.Now().Add(timeout)
	var idleSince time.Time
	for {
		n := g.inflight.Load()
		if n <= 0 {
			if idleSince.IsZero() {
				idleSince = time.Now()
			} else if time.Since(idleSince) >= drainQuiet {
				return 0
			}
		} else {
			idleSince = time.Time{}
		}
		if n > 0 && time.Now().After(deadline) {
			if logf != nil {
				logf("[Shutdown] %d FUSE reads still running after %v", n, timeout)
			}
			return n
		}
		time.Sleep(20 * time.Millisecond)
	}
}
