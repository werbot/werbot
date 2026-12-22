package mcpserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// WarmIdle is how long the warm db_query, http_request and proxy sessions of a
// run stay open without a call.
const WarmIdle = 5 * time.Minute

var errWarmClosed = errors.New("warm pool closed")

// WarmPool keeps the warm sessions of each agent run: one dbquery.Pool,
// which also holds the http_request streams, and one MCP client session per
// proxied resource, closed after idle without a call. It is a cache of one replica, never state: a lost session opens
// again on the next call.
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

	// opening holds one session open at a time; it guards sessions and closed.
	// ponytail: one lock per run, per resource when runs proxy many slow upstreams.
	opening  sync.Mutex
	sessions map[string]*mcp.ClientSession
	closed   bool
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

// Session is the warm MCP client session of runID on resource, opened with
// open on its first use; the idle time of the run starts again when the last
// of its calls returns. release ends the use; release(true) also closes the
// session (its connection broke), so the next call opens another.
func (w *WarmPool) Session(ctx context.Context, runID uuid.UUID, resource string,
	open func(context.Context) (*mcp.ClientSession, error)) (*mcp.ClientSession, func(broken bool), error) {
	e, err := w.acquire(runID)
	if err != nil {
		return nil, nil, err
	}
	cs, err := e.session(ctx, resource, open)
	if err != nil {
		w.release(runID, e)
		return nil, nil, err
	}
	return cs, func(broken bool) {
		if broken {
			e.drop(resource, cs)
		}
		w.release(runID, e)
	}, nil
}

// session is the session of resource, opened with open when there is none.
func (e *warmRun) session(ctx context.Context, resource string, open func(context.Context) (*mcp.ClientSession, error)) (*mcp.ClientSession, error) {
	e.opening.Lock()
	defer e.opening.Unlock()
	if cs := e.sessions[resource]; cs != nil {
		return cs, nil
	}
	cs, err := open(ctx)
	if err != nil {
		return nil, err
	}
	if e.closed { // the pool closed while open ran
		_ = cs.Close()
		return nil, errWarmClosed
	}
	if e.sessions == nil {
		e.sessions = map[string]*mcp.ClientSession{}
	}
	e.sessions[resource] = cs
	return cs, nil
}

// drop closes cs and forgets it unless another session replaced it.
func (e *warmRun) drop(resource string, cs *mcp.ClientSession) {
	e.opening.Lock()
	if e.sessions[resource] == cs {
		delete(e.sessions, resource)
	}
	e.opening.Unlock()
	_ = cs.Close()
}

// close closes the db_query pool and the MCP sessions of the run.
func (e *warmRun) close() error {
	e.opening.Lock()
	sessions := e.sessions
	e.sessions, e.closed = nil, true
	e.opening.Unlock()
	errs := []error{e.pool.Close()}
	for _, cs := range sessions {
		errs = append(errs, cs.Close())
	}
	return errors.Join(errs...)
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
	_ = e.close() // a session that fails to close ends with its stream
}

// Close closes every pool and proxy session; a db_query session in use
// closes when its query returns. Query and Session fail after Close.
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
		errs = append(errs, e.close())
	}
	return errors.Join(errs...)
}
