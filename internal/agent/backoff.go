package agent

import (
	"math/rand/v2"
	"time"
)

// backoff yields exponentially growing delays with jitter: the n-th delay is uniform in
// [d/2, d] where d = min*2^n capped at max.
type backoff struct {
	min, max time.Duration
	cur      time.Duration
	rnd      func() float64 // [0,1); tests replace it
}

func newBackoff(min, max time.Duration) *backoff {
	return &backoff{min: min, max: max, rnd: rand.Float64}
}

func (b *backoff) Next() time.Duration {
	if b.cur == 0 {
		b.cur = b.min
	} else {
		b.cur *= 2
	}
	if b.cur > b.max {
		b.cur = b.max
	}
	half := b.cur / 2
	return half + time.Duration(b.rnd()*float64(b.cur-half))
}

func (b *backoff) Reset() { b.cur = 0 }
