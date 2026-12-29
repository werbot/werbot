package ratelimit

import (
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// allowed is how many of n requests of key pass at once.
func allowed[K comparable](l *Limiter[K], key K, perMinute int64, n int) (passed int) {
	for range n {
		if l.Allow(key, perMinute) {
			passed++
		}
	}
	return passed
}

func TestLimiterBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New[string]()
		assert.Equal(t, 600, allowed(l, "a", 600, 700))
		assert.Equal(t, 600, allowed(l, "b", 600, 700), "a bucket of its own")
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, 1, allowed(l, "a", 600, 5), "it fills evenly")
		time.Sleep(time.Hour)
		assert.Equal(t, 600, allowed(l, "a", 600, 700), "and holds one minute")
	})
}

func TestLimiterRateChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New[string]()
		assert.Equal(t, 100, allowed(l, "a", 600, 100))
		assert.Equal(t, 10, allowed(l, "a", 10, 100), "a smaller plan holds from the next request on")
		assert.Zero(t, allowed(l, "a", 600, 100), "a larger one fills from what is left")
		time.Sleep(time.Second)
		assert.Equal(t, 10, allowed(l, "a", 600, 100), "at its own speed")
	})
}

func TestLimiterWithoutLimit(t *testing.T) {
	l := New[string]()
	assert.Equal(t, 10_000, allowed(l, "a", 0, 10_000))
	assert.Equal(t, 10_000, allowed(l, "a", -1, 10_000))
	assert.Zero(t, len(l.buckets))
	assert.True(t, l.Allow("a", math.MaxInt64), "more than fits is as good as none")
}

func TestLimiterSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New[int]()
		for key := range 1000 {
			l.Allow(key, 60)
		}
		time.Sleep(sweepEvery / 2)
		l.Allow(1000, 60)
		assert.Equal(t, 1001, len(l.buckets), "not on each call")
		time.Sleep(sweepEvery / 2)
		l.Allow(1001, 60)
		assert.Equal(t, 1, len(l.buckets), "the full ones go")
		allowed(l, 1001, 60, 60)
		time.Sleep(sweepEvery - time.Second)
		allowed(l, 1001, 60, 60)
		time.Sleep(time.Second)
		l.Allow(1002, 60)
		assert.Equal(t, 2, len(l.buckets))
		assert.Equal(t, 1, allowed(l, 1001, 60, 60), "one that was empty stays as it was")
	})
}

func TestLimiterOverflow(t *testing.T) {
	l := New[int]()
	l.max = 3
	for key := range 3 {
		assert.True(t, l.Allow(key, 1))
		assert.False(t, l.Allow(key, 1))
	}
	assert.True(t, l.Allow(3, 1))
	assert.False(t, l.Allow(4, 1), "the keys above the bound share a bucket")
	assert.Equal(t, 3, len(l.buckets))
}

// TestLimiterFullRecovers: one request from each of as many keys as fit takes the room for a
// second, not until the next ordinary sweep. A bucket that was emptied stays as it is.
func TestLimiterFullRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New[int]()
		l.max = 100
		l.Allow(0, PublicRate) // the first call sweeps
		assert.EqualValues(t, PublicRate-1, allowed(l, 0, PublicRate, 2*int(PublicRate)))
		for key := range l.max {
			l.Allow(key, PublicRate)
		}
		assert.EqualValues(t, PublicRate, allowed(l, -1, PublicRate, 2*int(PublicRate)), "the shared bucket")
		assert.False(t, l.Allow(-2, PublicRate), "a stranger who comes now has none")
		time.Sleep(sweepFull)
		assert.EqualValues(t, PublicRate, allowed(l, -2, PublicRate, 2*int(PublicRate)), "but one of its own a second later")
		assert.Less(t, allowed(l, 0, PublicRate, int(PublicRate)), 30, "one that was empty has what a second gives")
	})
}

func TestRetryAfter(t *testing.T) {
	for perMinute, want := range map[int64]time.Duration{6000: time.Second, 600: time.Second, 60: time.Second, 59: 2 * time.Second,
		30: 2 * time.Second, 7: 9 * time.Second, 1: time.Minute, math.MaxInt32: time.Second} {
		assert.Equal(t, want, retryAfter(perMinute), perMinute)
	}
}

func BenchmarkLimiterAllow(b *testing.B) {
	l, keys := New[uuid.UUID](), make([]uuid.UUID, 5000)
	for i := range keys {
		keys[i] = uuid.New()
		l.Allow(keys[i], 6000)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		l.Allow(keys[i%len(keys)], 6000)
	}
}
