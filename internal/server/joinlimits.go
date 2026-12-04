package server

import (
	"context"
	"errors"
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
)

// buckets is a token bucket per key (a source address): burst tokens, one more every refill.
type buckets struct {
	burst  float64
	refill time.Duration

	mu sync.Mutex
	m  map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newBuckets(burst int, refill time.Duration) *buckets {
	return &buckets{burst: float64(burst), refill: refill, m: map[string]*bucket{}}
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

// purge forgets the buckets that are full again (a new one starts full) and returns how many
// remain.
func (bs *buckets) purge(now time.Time) int {
	bs.mu.Lock()
	defer bs.mu.Unlock()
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
	m  map[string][]*context.CancelCauseFunc
}

func newLivePolls(max int) *livePolls {
	return &livePolls{max: max, m: map[string][]*context.CancelCauseFunc{}}
}

// add registers a poll; past max, the oldest poll of key is ended with errSuperseded. It returns
// the function that unregisters the poll.
func (lp *livePolls) add(key string, cancel context.CancelCauseFunc) func() {
	p := &cancel
	lp.mu.Lock()
	defer lp.mu.Unlock()
	lp.m[key] = append(lp.m[key], p)
	if polls := lp.m[key]; len(polls) > lp.max {
		(*polls[0])(errSuperseded)
		lp.m[key] = polls[1:]
	}
	return func() {
		lp.mu.Lock()
		defer lp.mu.Unlock()
		polls := lp.m[key]
		for i, q := range polls {
			if q == p {
				polls = append(polls[:i:i], polls[i+1:]...)
				break
			}
		}
		if len(polls) == 0 {
			delete(lp.m, key)
		} else {
			lp.m[key] = polls
		}
	}
}
