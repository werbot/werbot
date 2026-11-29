package mcpserver

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// warmType is a resource type whose session is the dialed warmConn itself.
const warmType = "warm-test"

func init() {
	dbquery.Register(warmType, func(_ context.Context, nc net.Conn) (dbquery.Conn, error) { return nc.(*warmConn), nil })
}

// warmConn is a stream and its session at once; it answers with the
// dialer's query.
type warmConn struct {
	net.Conn // nil: the opener never touches the stream
	d        *warmDialer
	closed   atomic.Int32
}

func (c *warmConn) Query(ctx context.Context, _ dbquery.Query) (dbquery.Result, error) {
	if q := c.d.query.Load(); q != nil {
		return (*q)(ctx)
	}
	return dbquery.Result{Status: dbquery.StatusOK}, nil
}

func (c *warmConn) Close() error {
	c.closed.Add(1)
	return nil
}

// warmDialer records the streams it opened.
type warmDialer struct {
	query atomic.Pointer[func(context.Context) (dbquery.Result, error)]
	mu    sync.Mutex
	conns []*warmConn
}

func (d *warmDialer) dial(context.Context, string) (net.Conn, error) {
	c := &warmConn{d: d}
	d.mu.Lock()
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	return c, nil
}

func (d *warmDialer) opened() []*warmConn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.conns)
}

func (d *warmDialer) answer(f func(context.Context) (dbquery.Result, error)) { d.query.Store(&f) }

func (w *WarmPool) size() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.runs)
}

var warmQuery = dbquery.Query{Resource: "db", Text: "SELECT 1"}

func TestWarmPoolReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &warmDialer{}
		w := NewWarmPool(d.dial, WarmIdle)
		run := uuid.New()
		for range 2 {
			_, err := w.Query(t.Context(), run, warmType, warmQuery)
			require.NoError(t, err)
		}
		require.Len(t, d.opened(), 1, "one stream for both calls of a run")

		time.Sleep(WarmIdle + time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), d.opened()[0].closed.Load(), "closed after the idle time")
		assert.Zero(t, w.size(), "the run is dropped")

		_, err := w.Query(t.Context(), run, warmType, warmQuery)
		require.NoError(t, err)
		d.answer(func(context.Context) (dbquery.Result, error) {
			time.Sleep(6 * time.Minute)
			return dbquery.Result{Status: dbquery.StatusOK}, nil
		})
		go func() { _, _ = w.Query(t.Context(), run, warmType, warmQuery) }()
		time.Sleep(WarmIdle + time.Second)
		synctest.Wait()
		long := d.opened()[1]
		assert.Zero(t, long.closed.Load(), "not closed during a call")
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Zero(t, long.closed.Load(), "the idle time starts when the call returns")
		time.Sleep(WarmIdle)
		synctest.Wait()
		assert.Equal(t, int32(1), long.closed.Load())

		d.answer(func(context.Context) (dbquery.Result, error) { return dbquery.Result{}, errors.New("stream broken") })
		_, err = w.Query(t.Context(), run, warmType, warmQuery)
		require.ErrorContains(t, err, "stream broken")
		d.answer(func(context.Context) (dbquery.Result, error) { return dbquery.Result{Status: dbquery.StatusOK}, nil })
		_, err = w.Query(t.Context(), run, warmType, warmQuery)
		require.NoError(t, err)
		conns := d.opened()
		require.Len(t, conns, 4, "a broken stream opens again")
		assert.Equal(t, int32(1), conns[2].closed.Load())
		require.NoError(t, w.Close())
	})
}

// A timer that fired while a call took the run and returned closes
// nothing: the idle time starts again at that call.
func TestWarmPoolStaleExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &warmDialer{}
		w := NewWarmPool(d.dial, WarmIdle)
		run := uuid.New()
		_, err := w.Query(t.Context(), run, warmType, warmQuery)
		require.NoError(t, err)
		time.Sleep(time.Minute)
		_, err = w.Query(t.Context(), run, warmType, warmQuery)
		require.NoError(t, err)
		w.expire(run, w.runs[run]) // the first timer, late
		assert.Zero(t, d.opened()[0].closed.Load(), "not closed a moment after a call")
		assert.Equal(t, 1, w.size())
		time.Sleep(WarmIdle + time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), d.opened()[0].closed.Load(), "closed idle after the last call")
	})
}

// An entry in use is never expired, whatever its idle time says.
func TestWarmPoolExpireInUse(t *testing.T) {
	d := &warmDialer{}
	w := NewWarmPool(d.dial, WarmIdle)
	run := uuid.New()
	_, err := w.Query(t.Context(), run, warmType, warmQuery)
	require.NoError(t, err)
	e, err := w.acquire(run)
	require.NoError(t, err)
	e.idleAt = time.Time{} // as if the last call returned long ago
	w.expire(run, e)
	assert.Zero(t, d.opened()[0].closed.Load(), "the pool of a call in use stays open")
	assert.Equal(t, 1, w.size(), "the entry is kept")
	w.release(run, e)
	require.NoError(t, w.Close())
}

func TestWarmPoolConcurrent(t *testing.T) {
	d := &warmDialer{}
	w := NewWarmPool(d.dial, WarmIdle)
	runs := []uuid.UUID{uuid.New(), uuid.New()}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			_, err := w.Query(t.Context(), runs[i%2], warmType, warmQuery)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, 2, w.size(), "one pool per run")
	require.NoError(t, w.Close())
	for _, c := range d.opened() {
		assert.Equal(t, int32(1), c.closed.Load())
	}
}

func TestWarmPoolClose(t *testing.T) {
	d := &warmDialer{}
	w := NewWarmPool(d.dial, WarmIdle)
	for range 2 {
		_, err := w.Query(t.Context(), uuid.New(), warmType, warmQuery)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	conns := d.opened()
	require.Len(t, conns, 2)
	for _, c := range conns {
		assert.Equal(t, int32(1), c.closed.Load())
	}
	_, err := w.Query(t.Context(), uuid.New(), warmType, warmQuery)
	assert.EqualError(t, err, "warm pool closed")
	assert.Len(t, d.opened(), 2, "nothing dials after Close")
}

// BenchmarkWarmPoolQuery measures what WarmPool adds to a call over a
// session that answers at once (budget: p99 ≤ 10 µs).
func BenchmarkWarmPoolQuery(b *testing.B) {
	d := &warmDialer{}
	w := NewWarmPool(d.dial, WarmIdle)
	defer func() { _ = w.Close() }()
	run := uuid.New()
	var lat []time.Duration
	for b.Loop() {
		start := time.Now()
		if _, err := w.Query(b.Context(), run, warmType, warmQuery); err != nil {
			b.Fatal(err)
		}
		lat = append(lat, time.Since(start))
	}
	slices.Sort(lat)
	pct := func(p int) float64 { return float64(lat[(len(lat)-1)*p/100].Nanoseconds()) / 1e3 }
	b.ReportMetric(pct(50), "p50-us")
	b.ReportMetric(pct(99), "p99-us")
}
