package mcpserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// WarmIdle is how long the warm db_query sessions of a run stay open
// without a call.
const WarmIdle = 5 * time.Minute

var errWarmClosed = errors.New("warm pool closed")

// WarmPool keeps the warm db_query sessions of each agent run: one
// dbquery.Pool per run, closed after idle without a call. It is a cache of
// one replica, never state: a lost session opens again on the next call.
type WarmPool struct {
	dial dbquery.Dialer
	idle time.Duration

	mu     sync.Mutex
	runs   map[uuid.UUID]*warmRun
	closed bool
}

// warmRun is the pool of one run; timer runs only while no call uses it,
// from idleAt, when the last call returned.
type warmRun struct {
	pool   *dbquery.Pool
	inUse  int
	idleAt time.Time
	timer  *time.Timer
}

// NewWarmPool opens the streams of every run with dial.
func NewWarmPool(dial dbquery.Dialer, idle time.Duration) *WarmPool {
	return &WarmPool{dial: dial, idle: idle, runs: map[uuid.UUID]*warmRun{}}
}

// Query runs q on the warm session of runID; the idle time of the run
// starts again when the last of its calls returns.
func (w *WarmPool) Query(ctx context.Context, runID uuid.UUID, typ string, q dbquery.Query) (dbquery.Result, error) {
	e, err := w.acquire(runID)
	if err != nil {
		return dbquery.Result{}, err
	}
	defer w.release(runID, e)
	return e.pool.Query(ctx, typ, q)
}

func (w *WarmPool) acquire(runID uuid.UUID) (*warmRun, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errWarmClosed
	}
	e := w.runs[runID]
	if e == nil {
		e = &warmRun{pool: dbquery.NewPool(w.dial)}
		w.runs[runID] = e
	}
	e.inUse++
	if e.timer != nil {
		e.timer.Stop()
	}
	return e, nil
}

func (w *WarmPool) release(runID uuid.UUID, e *warmRun) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e.inUse--
	e.idleAt = time.Now()
	switch {
	case e.inUse > 0 || w.closed:
	case e.timer == nil:
		e.timer = time.AfterFunc(w.idle, func() { w.expire(runID, e) })
	default:
		e.timer.Reset(w.idle)
	}
}

// expire closes the pool of runID unless a call took it since the timer
// fired: it is in use, or a call returned less than idle ago (the timer is
// armed again).
func (w *WarmPool) expire(runID uuid.UUID, e *warmRun) {
	w.mu.Lock()
	if w.runs[runID] != e || e.inUse > 0 || time.Since(e.idleAt) < w.idle {
		w.mu.Unlock()
		return
	}
	delete(w.runs, runID)
	w.mu.Unlock()
	_ = e.pool.Close() // a session that fails to close ends with its stream
}

// Close closes every pool; a session in use closes when its query returns.
// Query fails after Close.
func (w *WarmPool) Close() error {
	w.mu.Lock()
	runs := w.runs
	w.runs, w.closed = map[uuid.UUID]*warmRun{}, true
	w.mu.Unlock()
	var errs []error
	for _, e := range runs {
		if e.timer != nil {
			e.timer.Stop()
		}
		errs = append(errs, e.pool.Close())
	}
	return errors.Join(errs...)
}
