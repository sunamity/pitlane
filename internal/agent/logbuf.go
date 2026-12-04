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
//
// The server requeues a job whose lease has not been extended for the lease TTL. So once the
// uploader has had no successful post for a full TTL, another machine may already run the job:
// the uploader then calls onStale (kill, no report) instead of retrying forever. It measures
// from the moment the last successful post was sent, never later than the server extended the
// lease, on the monotonic clock.
type uploader struct {
	c        logClient
	jobID    string
	lease    string
	buf      *logBuffer
	interval time.Duration
	chunk    int
	ttl      time.Duration    // lease TTL (0: defaultLeaseTTL)
	now      func() time.Time // clock (nil: time.Now); tests inject a fake one
	onCancel func()           // the server asked to stop the job
	onStale  func()           // the lease moved on or was lost: kill, no report

	mu sync.Mutex // serialises sync calls (ticker and final flush)

	okMu   sync.Mutex
	lastOK time.Time // when the last successful post was sent (start: when the uploader began)
}

const (
	defaultChunk    = 1 << 20
	defaultLeaseTTL = 30 * time.Second
)

var errStaleLease = errors.New("lease is stale")

func (u *uploader) clock() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

func (u *uploader) leaseTTL() time.Duration {
	if u.ttl > 0 {
		return u.ttl
	}
	return defaultLeaseTTL
}

// start sets the heartbeat reference to now: the lease was granted just before.
func (u *uploader) start() {
	u.okMu.Lock()
	defer u.okMu.Unlock()
	if u.lastOK.IsZero() {
		u.lastOK = u.clock()
	}
}

// ok records a successful post that was sent at sent.
func (u *uploader) ok(sent time.Time) {
	u.okMu.Lock()
	defer u.okMu.Unlock()
	if sent.After(u.lastOK) {
		u.lastOK = sent
	}
}

// remaining is how long the lease surely lasts on the server without another successful post.
func (u *uploader) remaining() time.Duration {
	u.okMu.Lock()
	defer u.okMu.Unlock()
	if u.lastOK.IsZero() {
		return u.leaseTTL()
	}
	return u.leaseTTL() - u.clock().Sub(u.lastOK)
}

// revoked reports errors after which the machine may no longer run the job: the lease moved on,
// or the machine's token was revoked (machines.remove) or lost its scope.
func revoked(err error) bool {
	return isCode(err, api.CodeStaleLease) || isCode(err, api.CodeUnauthorized) || isCode(err, api.CodeForbidden)
}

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
		sent := u.clock()
		reply, err := u.c.Log(ctx, u.jobID, u.lease, off, p)
		if err == nil {
			u.ok(sent)
		}
		if err != nil {
			if revoked(err) {
				if u.onStale != nil {
					u.onStale()
				}
				return fmt.Errorf("%w: %v", errStaleLease, err)
			}
			var lc *logConflict
			if errors.As(err, &lc) && conflicts < 3 {
				// The server holds a different amount than we thought: resend from its offset.
				conflicts++
				u.buf.ack(lc.accepted)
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

// loop syncs every interval until ctx ends. A failed post is retried on the next tick, but no
// post may outlast the lease: once a full TTL has passed without a successful post, the server
// has requeued the job, so loop calls onStale and returns.
func (u *uploader) loop(ctx context.Context, logf func(string, ...any)) {
	u.start()
	t := time.NewTicker(u.interval)
	defer t.Stop()
	for {
		left := u.remaining()
		if left > 0 {
			callCtx, cancel := context.WithTimeout(ctx, left)
			err := u.sync(callCtx)
			cancel()
			if errors.Is(err, errStaleLease) {
				if logf != nil {
					logf("job %s: %v; stopping it without a report", u.jobID, err)
				}
				return
			}
			if err != nil && ctx.Err() == nil && logf != nil {
				logf("job %s: log upload: %v", u.jobID, err)
			}
			left = u.remaining()
		}
		if left <= 0 && ctx.Err() == nil {
			if logf != nil {
				logf("job %s: no successful heartbeat for %s (the lease TTL); the server has requeued the job, stopping it without a report",
					u.jobID, u.leaseTTL())
			}
			if u.onStale != nil {
				u.onStale()
			}
			return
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
			if _, ok := err.(*logConflict); !ok {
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
