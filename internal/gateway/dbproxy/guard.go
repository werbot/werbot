package dbproxy

import (
	"cmp"
	"context"
	"encoding/json"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// logBuffer is how many querylog entries wait for the recording before Log
// blocks. The queue holds pointers: an idle Guard costs 8 bytes a slot, not
// an Entry (about 384 bytes) a slot, and every session has one.
const logBuffer = 1024

// logBytes is how many bytes of their texts wait there before Log blocks: the
// end of the session writes them. A longer entry waits alone.
const logBytes = 1 << 20

// classifyEnding is how long after the end of its session began the writer
// still classifies. It does not wait longer for a text of longText bytes that
// it has begun: the time of one does not follow from its length. A shorter one
// takes tens of milliseconds at most, and to watch it would cost 2 µs a line.
const (
	classifyEnding = time.Second
	longText       = 4 << 10
)

// GuardConfig configures a Guard; Type labels its metrics and names its
// action, Action when set ("<type>.query" otherwise). Cache names the class
// cache it shares, Type when empty: Guards whose dialects may classify one
// text differently need different names, from a bounded set. Dialect
// classifies the texts (nil for tool calls, which carry their classes),
// Options.SecretTables mark secrets; QualifyTables matches a table without a
// schema against them as "<Op.DB>.<table>" (MySQL, where the database is the
// schema); Broken reports the dialect's broken parser latch (nil: none).
type GuardConfig struct {
	Type, Action  string
	Cache         string
	Dialect       Dialect
	Options       sqlclass.Options
	QualifyTables bool
	Broken        func() bool
	Metrics       *metrics.Registry // the session's registry; nil means a private one
}

// Guard checks one session's database operations and writes their querylog
// lines to the session's recording in order, off the caller's goroutine.
// All its methods are safe for concurrent use: the requests of a session may
// call Check in parallel, and the checks, with their policy evaluation, run
// one after another (checkMu). An approval wait stops no other request.
type Guard struct {
	h            gateway.SessionHooks
	person       string // whose session it is
	action       string
	dialect      Dialect
	secretTables []string
	qualify      bool
	names        qualifiedNames // of QualifyTables
	classes      *classCache
	brokenFn     func() bool

	overhead *metrics.Histogram
	blocked  *metrics.Counter
	hits     *metrics.Counter
	broken   *metrics.Gauge

	// checkMu guards state; it is never held while a hook asks for an
	// approval or reports a denial.
	// ponytail: one lock per session; shard it if profiles show contention
	checkMu sync.Mutex
	state   // of Check and Approve

	mu     sync.RWMutex // held for reading by Log, for writing by Close
	closed bool
	ch     chan *Entry
	room   *semaphore.Weighted // of logBytes
	done   chan struct{}       // closed when the writer has written every entry
	ending sync.Once
	late   context.Context // ends when classifyEnding is over
	end    context.CancelFunc
}

// NewGuard returns the Guard of s with its hooks h and starts its querylog
// writer; Close stops it. Zero hooks (no PDP) check nothing: every operation
// is allowed.
func NewGuard(s *gateway.Session, h gateway.SessionHooks, cfg GuardConfig) *Guard {
	reg := cfg.Metrics
	if reg == nil {
		reg = metrics.NewRegistry()
	}
	action := cfg.Action
	if action == "" {
		action = cfg.Type + ".query"
	}
	g := &Guard{
		h: h, person: s.User.ID.String(), action: action, dialect: cfg.Dialect, secretTables: cfg.Options.SecretTables,
		qualify: cfg.QualifyTables, classes: classCacheOf(cmp.Or(cfg.Cache, cfg.Type)), brokenFn: cfg.Broken,
		overhead: reg.Histogram("werbot_gateway_query_overhead_seconds",
			"Time the gateway spends checking one database operation.", OverheadBuckets, "type", cfg.Type),
		blocked: reg.Counter("werbot_gateway_querylog_blocked_total",
			"Querylog writes that waited for a full buffer.", "type", cfg.Type),
		hits: reg.Counter("werbot_gateway_query_cache_hits_total",
			"Operation texts whose classes came from the shared class cache.", "type", cfg.Type),
		ch:   make(chan *Entry, logBuffer),
		room: semaphore.NewWeighted(logBytes),
		done: make(chan struct{}),
	}
	g.late, g.end = context.WithCancel(context.Background()) //nolint:gosec // End calls it
	if cfg.Broken != nil {
		g.broken = reg.Gauge("werbot_gateway_sql_parser_broken", "1 while the SQL parser is broken until restart.", "type", cfg.Type)
		g.noteBroken()
	}
	g.start(g)
	go func() {
		defer close(g.done)
		for e := range g.ch {
			g.logClasses(e)
			g.record(s.Recording, *e)
			g.room.Release(e.held())
		}
	}()
	return g
}

// record writes the querylog line e, without the session's credential
// (SessionHooks.Redact), to rec; under an output filter the line as JSON
// passed through it (Ruling G2). A filter error writes no line: the
// failed filter drops every later one and ends the session.
func (g *Guard) record(rec gateway.RecordingSink, e Entry) {
	if g.h.Redact != nil {
		e = e.redacted(g.h.Redact)
	}
	if g.h.Filter == nil {
		_ = rec.Event(e) // a lost line is the recording's failure; it ends the recording
		return
	}
	line, err := e.MarshalJSON()
	if err == nil {
		line, err = g.h.Filter.JSON(line)
	}
	if err == nil {
		_ = rec.Event(json.RawMessage(line))
	}
}

// Check judges op and measures the overhead. Without a PDP it allows; a
// person whose policy has no rule for the operations takes the fast path
// (allowed, classified later for the querylog only), except for file
// operations, which always reach the PDP. It does not request an
// approval: a Verdict with Obligations ["approval"] goes to Approve. A
// repeated text or prepared execute does not allocate.
func (g *Guard) Check(ctx context.Context, op Op) (Verdict, error) {
	t0 := time.Now()
	v, denied := g.check(ctx, op, t0)
	if denied {
		g.denied(op.Text, v.Classes, v.PolicyIDs)
	}
	g.overhead.Observe(time.Since(t0).Seconds())
	return v, nil
}

// Classify is the classification of text through the shared class cache
// (a transient result is not cached), without the session's secret tables.
func (g *Guard) Classify(text string) sqlclass.Result {
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	return g.cached(g.late, text, g.sum(text)).res
}

// Free reports that no rule applies to the session on the current snapshot:
// it has no PDP, or its user is a person whose policy has no rule for the
// operations. A caller may then forward an operation other than a file op
// without preparing it for Check; an op it does pass to Check must be
// complete (Fields), because a rule may have come since.
func (g *Guard) Free() bool {
	if g.h.PDP == nil {
		return true
	}
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	g.refresh()
	return g.unruled()
}

// Name names the statement of the last Parse with an empty name: a protocol
// whose database numbers a statement only in its reply (MySQL's PREPARE_OK)
// checks the Parse unnamed, then names it. Without an unnamed statement it
// does nothing.
func (g *Guard) Name(statement string) {
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	if st, ok := g.stmts[""]; ok {
		delete(g.stmts, "")
		g.stmts[statement] = st
	}
}

// End tells that the session ends: classifyEnding from now on a text that no
// cache knows is not classified any more. Log goes on.
func (g *Guard) End() {
	g.ending.Do(func() { time.AfterFunc(classifyEnding, g.end) })
}

// Log queues e for the querylog. A full buffer blocks the caller rather than
// lose the line. After Close, Log does nothing.
func (g *Guard) Log(e Entry) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed {
		return
	}
	if n := e.held(); !g.room.TryAcquire(n) {
		g.blocked.Inc()
		_ = g.room.Acquire(context.Background(), n)
	}
	select {
	case g.ch <- &e:
	default:
		g.blocked.Inc()
		g.ch <- &e
	}
}

// Close waits until every queued entry is written; a repeated Close only waits.
func (g *Guard) Close() {
	g.End()
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.ch)
	}
	g.mu.Unlock()
	<-g.done
}
