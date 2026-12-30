package rate_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/rate"
)

var letters = []rate.Limit{{N: 3, Window: time.Hour}, {N: 6, Window: 24 * time.Hour}}

// later moves every counted call into the past, as if d had gone by.
func later(t *testing.T, sys *pgxpool.Pool, d time.Duration) {
	t.Helper()
	// in two steps, so that no row takes the key of another one on the way
	for _, by := range []time.Duration{-1000 * time.Hour, 1000*time.Hour - d} {
		_, err := sys.Exec(t.Context(), "UPDATE rate_limit SET window_start = window_start + make_interval(secs => $1)", by.Seconds())
		require.NoError(t, err)
	}
}

// TestAllowSliding: both limits hold in every window, a refused call counts nowhere and hears
// when the next one is allowed, and another key has its own count.
func TestAllowSliding(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	allow := func(key string) (bool, time.Duration) {
		ok, again, err := rate.AllowSliding(t.Context(), pool, key, letters...)
		require.NoError(t, err)
		if ok {
			require.Zero(t, again)
			return ok, 0
		}
		return ok, time.Until(again)
	}
	passes := func(what string) {
		t.Helper()
		ok, _ := allow("a")
		require.True(t, ok, what)
	}
	refused := func(what string, wait time.Duration) {
		t.Helper()
		ok, again := allow("a")
		require.False(t, ok, what)
		assert.InDelta(t, wait.Seconds(), again.Seconds(), 60, what)
	}
	passes("1")
	later(t, sys, 40*time.Minute)
	passes("2")
	passes("3")
	refused("the 4th in an hour", 20*time.Minute)
	refused("a refusal does not put it off", 20*time.Minute)
	later(t, sys, 21*time.Minute)
	passes("4: the first is an hour old")
	refused("the 2nd and 3rd are not", 39*time.Minute)
	later(t, sys, time.Hour)
	passes("5")
	passes("6")
	later(t, sys, 2*time.Hour)
	refused("the 7th in a day", 24*time.Hour-(40+21+60+120)*time.Minute)
	ok, _ := allow("b")
	assert.True(t, ok, "another key")
	later(t, sys, 24*time.Hour-(40+21+60+120)*time.Minute+time.Second)
	passes("a day after the first")
	refused("the 2nd of the day is 40 minutes younger", 40*time.Minute)

	var rows int
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM rate_limit WHERE key = 'sliding:a'").Scan(&rows))
	assert.Equal(t, 7, rows, "one row for each allowed call")
}

// TestAllowSlidingAtOnce: of many calls at once exactly the limit passes.
func TestAllowSlidingAtOnce(t *testing.T) {
	pool, _ := dbtest.New(t)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			ok, _, err := rate.AllowSliding(context.Background(), pool, "k", letters...)
			assert.NoError(t, err)
			if ok {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 3, allowed.Load())
}

// TestAllowSlidingWaitsForItsKeyAlone: while somebody holds one key, a call with it gives up
// after some seconds and is refused; one with another key does not wait.
func TestAllowSlidingWaitsForItsKeyAlone(t *testing.T) {
	pool, _ := dbtest.New(t)
	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.Background()) }()
	_, err = holder.Exec(t.Context(), "SELECT pg_advisory_xact_lock(hashtextextended('sliding:held', 0))")
	require.NoError(t, err)

	start := time.Now()
	ok, _, err := rate.AllowSliding(t.Context(), pool, "other", letters...)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Less(t, time.Since(start), time.Second)
	ok, _, err = rate.AllowSliding(t.Context(), pool, "held", letters...)
	require.Error(t, err)
	assert.False(t, ok)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestAllowSlidingStoreErrorDenies(t *testing.T) {
	pool, _ := dbtest.New(t)
	pool.Close()
	ok, _, err := rate.AllowSliding(context.Background(), pool, "k", letters...)
	require.Error(t, err)
	assert.False(t, ok)
}

// TestGCKeepsSliding: the calls of AllowSliding stay for a day, fixed windows for two hours.
func TestGCKeepsSliding(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	_, err := sys.Exec(t.Context(), `INSERT INTO rate_limit (key, window_start, count) VALUES
		('sliding:a', now() - interval '24 hours 1 minute', 1), ('sliding:a', now() - interval '23 hours 59 minutes', 1),
		('login:sliding:a', now() - interval '3 hours', 1), ('sliding:b', now(), 1)`)
	require.NoError(t, err)
	n, err := rate.GC(t.Context(), pool, rate.GCOlderThan)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	var left int
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:%'").Scan(&left))
	assert.Equal(t, 2, left)
}
