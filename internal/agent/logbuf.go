package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sunamity/pitlane/internal/api"
)

// logBuffer holds the attempt's log bytes the server has not accepted yet. Offsets are absolute
// positions in the attempt's log; bytes before the server's accepted offset are dropped.
//
// Unsent bytes are capped (max, default defaultMaxUnsent): when the server is slow or out of
// reach, the oldest unsent bytes are dropped and replaced by one "[pitlane] dropped N bytes of
// log" line, so a chatty job cannot exhaust the agent's memory. Bytes handed out by pending and
// not yet answered (in flight) are never dropped, so an ack always covers the bytes that were
// sent. Consecutive drops grow the same marker line instead of adding new ones.
type logBuffer struct {
	mu       sync.Mutex
	base     int64  // absolute offset of data[0]
	data     []byte // bytes from base on
	sent     int64  // bytes the server holds (its last "accepted")
	inflight int64  // absolute end of the bytes pending last handed out (0: none in flight)
	max      int    // cap on unsent bytes (0: defaultMaxUnsent)

	markAt  int64 // absolute offset of the current drop marker (valid while markLen > 0)
	markLen int
	dropped int64 // bytes the current marker stands for
}

const defaultMaxUnsent = 8 << 20

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.data = append(b.data, p...)
	b.trim()
	b.mu.Unlock()
	return len(p), nil
}

// trim drops the oldest droppable bytes while more than max unsent bytes are held.
func (b *logBuffer) trim() {
	limit := b.max
	if limit <= 0 {
		limit = defaultMaxUnsent
	}
	protect := max(b.sent, b.inflight, b.base) - b.base // data[:protect] is sent or in flight
	if protect > int64(len(b.data)) {
		protect = int64(len(b.data))
	}
	if int64(len(b.data))-protect <= int64(limit) {
		return
	}
	rest := b.data[protect:]
	if b.markLen > 0 && b.markAt == b.base+protect {
		rest = rest[b.markLen:] // the marker is still unsent: rewrite it with the new total
	} else {
		b.dropped = 0
	}
	// Keep the newest bytes that fit next to the marker; the marker is at most as long as one
	// counting every byte of rest.
	room := limit - len(markerLine(b.dropped+int64(len(rest))))
	drop := max(len(rest)-max(room, 0), 0)
	// Resume at a line start when one is near, so the kept part does not begin mid-line.
	if i := bytes.IndexByte(rest[drop:min(len(rest), drop+1024)], '\n'); i >= 0 {
		drop += i + 1
	}
	b.dropped += int64(drop)
	marker := markerLine(b.dropped)
	out := make([]byte, 0, int(protect)+len(marker)+len(rest)-drop)
	out = append(out, b.data[:protect]...)
	out = append(out, marker...)
	out = append(out, rest[drop:]...)
	b.data = out
	b.markAt, b.markLen = b.base+protect, len(marker)
}

func markerLine(n int64) string { return fmt.Sprintf("[pitlane] dropped %d bytes of log\n", n) }

// Size is the total number of bytes written so far (drop markers in place of dropped bytes).
func (b *logBuffer) Size() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base + int64(len(b.data))
}

// pending returns the offset the server expects next and up to max bytes from there (a copy).
// The bytes stay in flight, and are never dropped, until ack or unpin.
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
	b.inflight = b.base + end
	return b.base + start, append([]byte(nil), b.data[start:end]...)
}

// unpin ends the in-flight range after a failed post: those bytes may be dropped again.
func (b *logBuffer) unpin() {
	b.mu.Lock()
	b.inflight = 0
	b.mu.Unlock()
}

// ack records that the server holds accepted bytes and drops what it no longer needs.
func (b *logBuffer) ack(accepted int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inflight = 0
	if total := b.base + int64(len(b.data)); accepted > total {
		accepted = total
	}
	b.sent = accepted
	if drop := accepted - b.base; drop > 0 {
		// Copy rather than reslice so the dropped prefix can be garbage-collected.
		b.data = append([]byte(nil), b.data[drop:]...)
		b.base = accepted
	}
	b.trim() // bytes that were in flight but not accepted count as unsent again
}

// unsent is how many written bytes the server does not hold yet.
func (b *logBuffer) unsent() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base + int64(len(b.data)) - max(b.sent, b.base)
}

// logClient is the part of the machine protocol the uploader needs (an interface for tests).
type logClient interface {
	Log(ctx context.Context, jobID, lease string, offset int64, p []byte, mem int64, phase string) (api.LogReply, error)
}

// uploader posts the log to machine.log; every post (empty or not) is also the lease heartbeat.
//
// The server requeues a job whose lease has not been extended for the lease TTL, unless it
// stalled itself and could not take the heartbeats: then it gives the lease a fresh TTL. So the
// uploader keeps the job through a full TTL without a successful post, and calls onStale (kill,
// no report) when the server answers that the lease is gone, or after giveUp without a successful
// post instead of retrying forever. It measures from the moment the last successful post was
// sent, never later than the server extended the lease, on the monotonic clock.
type uploader struct {
	c         logClient
	jobID     string
	lease     string
	buf       *logBuffer
	interval  time.Duration
	chunk     int
	ttl       time.Duration    // lease TTL (0: defaultLeaseTTL)
	now       func() time.Time // clock (nil: time.Now); tests inject a fake one
	onCancel  func()           // the server asked to stop the job
	onPreempt func()           // the server asked to stop the job for a higher-priority one
	onStale   func()           // the lease moved on or was lost: kill, no report
	mem       func() int64     // the memory the job uses now, sent with each post (nil: none)
	phase     func() string    // what the attempt is doing now (api.Phase*), sent with each post (nil: none)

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

// giveUp is how long the job runs on without a successful post: four lease TTLs. A server that
// stalled keeps the lease (it gives it a fresh TTL once it takes requests again); one that is
// reachable and requeued the job says so at the next post.
func (u *uploader) giveUp() time.Duration { return 4 * u.leaseTTL() }

// remaining is how long the job runs on without another successful post (giveUp).
func (u *uploader) remaining() time.Duration {
	u.okMu.Lock()
	defer u.okMu.Unlock()
	if u.lastOK.IsZero() {
		return u.giveUp()
	}
	return u.giveUp() - u.clock().Sub(u.lastOK)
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
		var mem int64
		if u.mem != nil {
			mem = u.mem()
		}
		var phase string
		if u.phase != nil {
			phase = u.phase()
		}
		reply, err := u.c.Log(ctx, u.jobID, u.lease, off, p, mem, phase)
		if err == nil {
			u.ok(sent)
		}
		if err != nil {
			u.buf.unpin()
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
		if reply.Preempt && !reply.Cancel && u.onPreempt != nil {
			u.onPreempt()
		}
		if len(p) == 0 {
			return nil
		}
		if reply.Accepted <= off {
			return fmt.Errorf("server accepted no log bytes at offset %d", off)
		}
	}
}

// loop syncs every interval until ctx ends. A failed post is retried on the next tick, each one
// for at most a lease TTL. A full TTL without a successful post does not stop the job: the server
// may itself have stalled and not taken the heartbeats, and then it keeps the lease. The job runs
// on until the server answers that the lease is gone (onStale), or until giveUp (four TTLs) passed
// without a successful post: then loop calls onStale and returns.
func (u *uploader) loop(ctx context.Context, logf func(string, ...any)) {
	u.start()
	t := time.NewTicker(u.interval)
	defer t.Stop()
	warned := false
	for {
		left := u.remaining()
		if left > 0 {
			callCtx, cancel := context.WithTimeout(ctx, min(left, u.leaseTTL()))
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
		if late := u.giveUp() - left; late >= u.leaseTTL() && left > 0 && !warned && ctx.Err() == nil {
			warned = true
			if logf != nil {
				logf("job %s: no successful heartbeat for %s (the lease TTL); the job runs on until the server answers, at most %s more",
					u.jobID, u.leaseTTL(), left.Round(time.Second))
			}
		} else if late < u.leaseTTL() {
			warned = false
		}
		if left <= 0 && ctx.Err() == nil {
			if logf != nil {
				logf("job %s: no successful heartbeat for %s; the server has surely requeued the job, stopping it without a report",
					u.jobID, u.giveUp())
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
