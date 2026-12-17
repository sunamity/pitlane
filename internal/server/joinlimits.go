package server

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// Limits on the two unauthenticated join request operations, enforced in memory before they
// reach the store (whose own limits need its connection).
const (
	// joinBurst and joinRefill: each source address may ask to join joinBurst times at once,
	// then once per joinRefill (5 an hour).
	joinBurst  = 3
	joinRefill = time.Hour / 5
	// maxJoinPolls bounds the open polls of join requests, server-wide; maxPollsPerRequest the
	// open polls of one request (by id and secret): a newer one ends the oldest.
	maxJoinPolls       = 100
	maxPollsPerRequest = 2
	// maxBuckets bounds the addresses with a bucket; when it is full and none can be forgotten,
	// new addresses are refused until some refill.
	maxBuckets = 4096
)

// bucketKey is the bucket of an address: itself, or its /64 for IPv6, which one host can fill.
func bucketKey(source string) string {
	a, err := netip.ParseAddr(source)
	if err != nil || a.Is4() {
		return source
	}
	p, _ := a.Prefix(64)
	return p.String()
}

// buckets is a token bucket per key (a source address): burst tokens, one more every refill.
type buckets struct {
	burst  float64
	refill time.Duration
	max    int // buckets at most

	mu sync.Mutex
	m  map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newBuckets(burst int, refill time.Duration, max int) *buckets {
	return &buckets{burst: float64(burst), refill: refill, max: max, m: map[string]*bucket{}}
}

// level is b's tokens at now.
func (bs *buckets) level(b *bucket, now time.Time) float64 {
	return min(bs.burst, b.tokens+float64(now.Sub(b.at))/float64(bs.refill))
}

// take takes a token for key at now, reporting whether there was one.
func (bs *buckets) take(key string, now time.Time) bool {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b, ok := bs.m[key]
	if !ok {
		if len(bs.m) >= bs.max && bs.purgeLocked(now) >= bs.max {
			return false
		}
		b = &bucket{tokens: bs.burst, at: now}
		bs.m[key] = b
	}
	b.tokens, b.at = bs.level(b, now), now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// peek reports whether key has a token at now, without taking it.
func (bs *buckets) peek(key string, now time.Time) bool {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b, ok := bs.m[key]
	return !ok || bs.level(b, now) >= 1
}

// purge forgets the buckets that are full again (a new one starts full) and returns how many
// remain.
func (bs *buckets) purge(now time.Time) int {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	return bs.purgeLocked(now)
}

func (bs *buckets) purgeLocked(now time.Time) int {
	for k, b := range bs.m {
		if bs.level(b, now) >= bs.burst {
			delete(bs.m, k)
		}
	}
	return len(bs.m)
}

// errSuperseded ends a join request poll that a newer poll of the same request replaced.
var errSuperseded = errors.New("superseded by a newer poll")

// livePolls tracks the open polls per key (a request id and its secret's hash), oldest first.
type livePolls struct {
	max int

	mu sync.Mutex
	m  map[string][]*livePoll
}

type livePoll struct{ cancel context.CancelCauseFunc }

func newLivePolls(max int) *livePolls { return &livePolls{max: max, m: map[string][]*livePoll{}} }

// add opens a poll of key: its context ends with errSuperseded when it is the oldest of more
// than max. done unregisters it.
func (lp *livePolls) add(parent context.Context, key string) (ctx context.Context, done func()) {
	ctx, cancel := context.WithCancelCause(parent)
	p := &livePoll{cancel}
	lp.mu.Lock()
	defer lp.mu.Unlock()
	lp.m[key] = append(lp.m[key], p)
	if polls := lp.m[key]; len(polls) > lp.max {
		polls[0].cancel(errSuperseded)
		lp.m[key] = polls[1:]
	}
	return ctx, func() {
		cancel(nil)
		lp.mu.Lock()
		defer lp.mu.Unlock()
		if polls := slices.DeleteFunc(lp.m[key], func(q *livePoll) bool { return q == p }); len(polls) > 0 {
			lp.m[key] = polls
		} else {
			delete(lp.m, key)
		}
	}
}
