package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// logBuffer holds the attempt's log bytes the server has not accepted yet. Offsets are absolute
// positions in the attempt's log; bytes before the server's accepted offset are dropped.
type logBuffer struct {
	mu   sync.Mutex
	base int64  // absolute offset of data[0]
	data []byte // bytes from base on
	sent int64  // bytes the server holds (its last "accepted")
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.data = append(b.data, p...)
	b.mu.Unlock()
	return len(p), nil
}

// Size is the total number of bytes written so far.
func (b *logBuffer) Size() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base + int64(len(b.data))
}

// pending returns the offset the server expects next and up to max bytes from there (a copy).
func (b *logBuffer) pending(max int) (int64, []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := b.sent - b.base
	if start < 0 {
		start = 0 // ack dropped below what we still hold; resend what we have
	}
	end := int64(len(b.data))
	if end-start > int64(max) {
		end = start + int64(max)
	}
	if start >= end {
		return b.base + start, nil
	}
	return b.base + start, append([]byte(nil), b.data[start:end]...)
}

// ack records that the server holds accepted bytes and drops what it no longer needs.
func (b *logBuffer) ack(accepted int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if total := b.base + int64(len(b.data)); accepted > total {
		accepted = total
	}
	b.sent = accepted
	if drop := accepted - b.base; drop > 0 {
		// Copy rather than reslice so the dropped prefix can be garbage-collected.
		b.data = append([]byte(nil), b.data[drop:]...)
		b.base = accepted
	}
}

// unsent is how many written bytes the server does not hold yet.
func (b *logBuffer) unsent() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base + int64(len(b.data)) - max(b.sent, b.base)
}

// logClient is the part of the machine protocol the uploader needs (an interface for tests).
type logClient interface {
	Log(ctx context.Context, jobID, lease string, offset int64, p []byte) (api.LogReply, error)
}

// uploader posts the log to machine.log; every post (empty or not) is also the lease heartbeat.
type uploader struct {
	c        logClient
	jobID    string
	lease    string
	buf      *logBuffer
	interval time.Duration
	chunk    int
	onCancel func() // the server asked to stop the job
	onStale  func() // the lease moved on: kill, no report

	mu sync.Mutex // serialises sync calls (ticker and final flush)
}

const defaultChunk = 1 << 20

var errStaleLease = errors.New("lease is stale")

// sync posts everything pending (in chunks) or, with nothing pending, one heartbeat.
func (u *uploader) sync(ctx context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	chunk := u.chunk
	if chunk <= 0 {
		chunk = defaultChunk
	}
	conflicts := 0
	for first := true; ; first = false {
		off, p := u.buf.pending(chunk)
		if len(p) == 0 && !first {
			return nil
		}
		reply, err := u.c.Log(ctx, u.jobID, u.lease, off, p)
		if err != nil {
			if isCode(err, api.CodeStaleLease) {
				if u.onStale != nil {
					u.onStale()
				}
				return errStaleLease
			}
			var lc *api.LogConflict
			if errors.As(err, &lc) && conflicts < 3 {
				// The server holds a different amount than we thought: resend from its offset.
				conflicts++
				u.buf.ack(lc.Accepted)
				continue
			}
			return err
		}
		u.buf.ack(reply.Accepted)
		if reply.Cancel && u.onCancel != nil {
			u.onCancel()
		}
		if len(p) == 0 {
			return nil
		}
		if reply.Accepted <= off {
			return fmt.Errorf("server accepted no log bytes at offset %d", off)
		}
	}
}

// loop syncs every interval until ctx ends. A failed post is retried on the next tick; the server
// requeues the job if heartbeats stop for longer than the lease TTL.
func (u *uploader) loop(ctx context.Context, logf func(string, ...any)) {
	t := time.NewTicker(u.interval)
	defer t.Stop()
	for {
		if err := u.sync(ctx); err != nil {
			if errors.Is(err, errStaleLease) {
				return
			}
			if ctx.Err() == nil && logf != nil {
				logf("job %s: log upload: %v", u.jobID, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// flush pushes every remaining byte, retrying transient errors until ctx ends.
func (u *uploader) flush(ctx context.Context) error {
	bo := newBackoff(500*time.Millisecond, 5*time.Second)
	for {
		err := u.sync(ctx)
		if err == nil && u.buf.unsent() == 0 {
			return nil
		}
		if errors.Is(err, errStaleLease) {
			return err
		}
		if err != nil && !retryable(err) {
			if _, ok := err.(*api.LogConflict); !ok {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("flush log: %w (last error: %v)", ctx.Err(), err)
		case <-time.After(bo.Next()):
		}
	}
}
