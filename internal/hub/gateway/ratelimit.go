package gateway

import "time"

// bucket is a token bucket: up to burst tokens, refilled at rate per second.
// Not safe for concurrent use (each tunnel's read loop owns its own).
type bucket struct {
	rate, burst, tokens float64
	last                time.Time
}

func newBucket(rate, burst float64, now time.Time) *bucket {
	return &bucket{rate: rate, burst: burst, tokens: burst, last: now}
}

// take removes n tokens if available and reports whether it did.
func (b *bucket) take(n float64, now time.Time) bool {
	if b.rate <= 0 {
		return true // unlimited
	}
	b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}
