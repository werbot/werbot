// Package pg classifies PostgreSQL texts with libpg_query (go-pgquery, the
// PostgreSQL 17 grammar compiled to WebAssembly, no cgo). It registers the
// sqlclass.Postgres parser in init. The parser warms up lazily: the first
// call starts the warm-up in the background and every call before it ends is
// a transient opaque.
package pg

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	pgq "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func init() { sqlclass.Register(sqlclass.Postgres, parser{}) }

// acquireTimeout bounds the wait for a parser instance.
const acquireTimeout = 100 * time.Millisecond

// sem bounds the parser instances in use: go-pgquery keeps them in its own
// unbounded pool, so the semaphore caps that pool at GOMAXPROCS.
var sem = make(chan struct{}, runtime.GOMAXPROCS(0))

// eng is the process-wide parser state; tests swap it.
var eng = &engine{parse: pgquery.Parse, scan: pgquery.Scan}

// engine holds the warm-up and the broken-parser latch around the library.
type engine struct {
	parse func(string) (*pgq.ParseResult, error)
	scan  func(string) (*pgq.ScanResult, error)

	warmOnce, kick sync.Once
	warmErr        error
	ready, broken  atomic.Bool
}

type parser struct{}

// Classify classifies sql. A short text waits at most acquireTimeout for an
// instance; a costly one may wait and take longer (costly).
func (parser) Classify(sql string, opt sqlclass.Options) sqlclass.Result {
	return eng.classify(sql, opt)
}

// Warmup compiles the parser and fills the instance pool. It is idempotent:
// a second call returns the first result. A failure latches the parser as
// broken, so every later classification is a transient opaque.
func Warmup() error { return eng.warmup() }

// Broken reports whether the parser is unusable until the process restarts.
func Broken() bool { return eng.broken.Load() }

func (e *engine) classify(sql string, opt sqlclass.Options) sqlclass.Result {
	if e.broken.Load() || !e.isReady() {
		return sqlclass.Transient()
	}
	price := scanPrice(sql)
	if price > turnPrice {
		return e.costly(sql, price, opt)
	}
	r, _ := e.fast(sql, price)
	return r
}

// fast classifies sql, whose scan costs price, in the fast form. When the tree
// is too dear for that it returns the tokens instead.
func (e *engine) fast(sql string, price int) (r sqlclass.Result, dear []*pgq.ScanToken) {
	if !acquire() {
		return sqlclass.Transient(), nil
	}
	defer func() { <-sem }()
	scan, err := guarded(e.scan, sql)
	if isTrap(err) {
		return e.trapped(), nil
	}
	if err != nil || tooDeep(scan) {
		return sqlclass.Opaque(), nil
	}
	if price+treePrice(scan.GetTokens(), len(sql)) > maxPrice {
		return r, scan.GetTokens()
	}
	return e.parsed(sql), nil
}

// tokens scans sql, which is cheap to scan, in the fast form.
func (e *engine) tokens(sql string) ([]*pgq.ScanToken, error) {
	if !acquire() {
		return nil, errBusy
	}
	defer func() { <-sem }()
	scan, err := guarded(e.scan, sql)
	if isTrap(err) {
		e.trapped()
		return nil, errBusy
	}
	return scan.GetTokens(), err
}

// piece classifies sql, which is cheap, in the fast form.
func (e *engine) piece(sql string) sqlclass.Result {
	if !acquire() {
		return sqlclass.Transient()
	}
	defer func() { <-sem }()
	return e.parsed(sql)
}

// parsed classifies sql by its tree; the caller has an instance.
func (e *engine) parsed(sql string) sqlclass.Result {
	tree, err := guarded(e.parse, sql)
	if isTrap(err) {
		return e.trapped()
	}
	if err != nil {
		return sqlclass.Opaque()
	}
	return classes(tree)
}

// isReady reports a finished warm-up; before that it starts the warm-up in
// the background once.
func (e *engine) isReady() bool {
	if e.ready.Load() {
		return true
	}
	e.kick.Do(func() { go func() { _ = e.warmup() }() })
	return false
}

func acquire() bool {
	select {
	case sem <- struct{}{}:
		return true
	default:
	}
	t := time.NewTimer(acquireTimeout)
	defer t.Stop()
	select {
	case sem <- struct{}{}:
		return true
	case <-t.C:
		return false
	}
}
