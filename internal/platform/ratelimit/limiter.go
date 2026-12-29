// Package ratelimit bounds how many requests a minute one replica of the server takes from an
// organization, and from an address that nobody is signed in from. It counts in memory: a limit
// that must hold across the replicas is in the package rate.
package ratelimit

import (
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// maxKeys is how many buckets a Limiter has at most, beside the one of the overflow.
	maxKeys = 100_000
	// sweepEvery is how often a Limiter forgets the buckets that are full again.
	sweepEvery = time.Minute
	// sweepFull is sweepEvery while there is no room: whoever sends one request from each of
	// very many addresses keeps the buckets of the others out for no longer.
	sweepFull = time.Second
)

// Limiter has a token bucket for each key. It holds a minute of requests and fills evenly.
// Above maxKeys the new keys share one bucket until others are full again.
//
// ponytail: buckets of one replica, so N replicas take up to N times the rate; a count in
// PostgreSQL if a limit ever has to be exact.
type Limiter[K comparable] struct {
	mu       sync.Mutex
	buckets  map[K]*rate.Limiter
	overflow *rate.Limiter // nil: not used yet
	swept    time.Time
	max      int // buckets
}

// New returns an empty Limiter.
func New[K comparable]() *Limiter[K] {
	return &Limiter[K]{buckets: map[K]*rate.Limiter{}, max: maxKeys}
}

// Allow takes one request from the bucket of key, which holds perMinute requests, and reports
// whether there was one. When perMinute changes, the bucket keeps what it has, up to the new
// size. Without a limit (0 or less) it reports true and remembers nothing.
func (l *Limiter[K]) Allow(key K, perMinute int64) bool {
	if perMinute <= 0 {
		return true
	}
	burst := int(min(perMinute, math.MaxInt32))
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now() // under the lock: a bucket whose time goes back fills twice
	l.sweep(now)
	b := l.bucket(key, burst)
	if b.Burst() != burst {
		b.SetLimitAt(now, perSecond(burst))
		b.SetBurstAt(now, burst)
	}
	return b.AllowN(now, 1)
}

// bucket returns the bucket of key, a full one if there is none. The caller holds l.mu.
func (l *Limiter[K]) bucket(key K, burst int) *rate.Limiter {
	if b := l.buckets[key]; b != nil {
		return b
	}
	if len(l.buckets) < l.max {
		b := rate.NewLimiter(perSecond(burst), burst)
		l.buckets[key] = b
		return b
	}
	if l.overflow == nil {
		l.overflow = rate.NewLimiter(perSecond(burst), burst)
	}
	return l.overflow
}

// sweep forgets the full buckets, which say no more than none. The caller holds l.mu.
func (l *Limiter[K]) sweep(now time.Time) {
	every := sweepEvery
	if len(l.buckets) >= l.max {
		every = sweepFull
	}
	if now.Sub(l.swept) < every {
		return
	}
	l.swept = now
	for key, b := range l.buckets {
		if b.TokensAt(now) >= float64(b.Burst()) {
			delete(l.buckets, key)
		}
	}
}

func perSecond(perMinute int) rate.Limit { return rate.Limit(float64(perMinute) / 60) }

// retryAfter is the time after which an empty bucket of perMinute requests has one again, in
// whole seconds.
func retryAfter(perMinute int64) time.Duration {
	return time.Duration((59+perMinute)/perMinute) * time.Second
}
