package pg

import (
	"cmp"
	"context"
	"errors"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"time"

	pgq "github.com/pganalyze/pg_query_go/v6"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
	"github.com/werbot/werbot/internal/platform/sqlclass/pg/pgslow"
)

// turnPrice is the price, of about 500 bytes, from which on a text waits for
// places.
const turnPrice = 100_000

// Tests shrink both.
var (
	// waitLimit is how long a text waits for its places in all.
	waitLimit = 10 * time.Second
	// dearLimit is the time a text gets in the stoppable form: 1 MiB of rows
	// with four numbers takes it six seconds.
	dearLimit = 8 * time.Second
)

var (
	// turns are the places of the fast form for texts over turnPrice. Half of
	// the instances stay free for the shorter ones.
	turns = newQueue(max(1, runtime.GOMAXPROCS(0)/2), math.MaxInt)
	// dearPlaces are the places of the stoppable form. One person has one: who
	// comes next would wait dearLimit for it.
	dearPlaces = newQueue(dearCount(debug.SetMemoryLimit(-1), runtime.GOMAXPROCS(0)), 1)
)

// dearCount is how many texts the stoppable form parses at a time in a process
// with GOMEMLIMIT limit: as many as fit into an eighth of it, 256 MiB when none
// is set, on at most half of the CPUs, but always one. Their memory is not on
// the Go heap: GOMEMLIMIT does not see it.
func dearCount(limit int64, cpus int) int {
	total := int64(256 << 20)
	if limit != math.MaxInt64 {
		total = limit / 8
	}
	return max(1, min(int(total/pgslow.MemoryLimit), cpus/2, 4))
}

// job is the classification of one text over turnPrice.
type job struct {
	e         *engine
	ctx, wait context.Context // nobody needs the answer after ctx; wait is the end of the waiting
	person    string
	sql       string
}

// costly classifies a text whose scan costs price: in the fast form when it is
// cheap enough for that, else an INSERT by its rows in parts that are, else in
// the stoppable form.
func (e *engine) costly(sql string, price int, opt sqlclass.Options) (r sqlclass.Result) {
	ctx := cmp.Or(opt.Context, context.Background())
	wait, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	j := job{e: e, ctx: ctx, wait: wait, person: opt.Person, sql: sql}
	var all []*pgq.ScanToken
	if price > maxScanPrice {
		var err error
		switch all, err = j.scanRows(int(int64(len(sql))*piecePrice/int64(price)), piecePrice); {
		case errors.Is(err, errBusy):
			return sqlclass.Transient()
		case err != nil:
			return j.stoppable(j.scanned)
		case tooDeep(&pgq.ScanResult{Tokens: all}):
			return sqlclass.Opaque()
		}
	} else {
		if !turns.run(wait, j.person, func() { r, all = e.fast(sql, price) }) {
			return sqlclass.Transient()
		}
		if all == nil {
			return r
		}
	}
	if r, ok := j.inPieces(pieces(sql, all, piecePrice)); ok {
		return r
	}
	return j.stoppable(j.parsed)
}

// inPieces classifies an INSERT by its pieces, each on a turn of its own. Not
// ok: there are none, or one is opaque; what the whole is then only its own
// parse can tell.
func (j job) inPieces(parts []string) (r sqlclass.Result, ok bool) {
	rs := make([]sqlclass.Result, len(parts))
	for i, sql := range parts {
		if !turns.run(j.wait, j.person, func() { rs[i] = j.e.piece(sql) }) || rs[i].Transient {
			return sqlclass.Transient(), true
		}
		if slices.Contains(rs[i].Classes, shellclass.Opaque) {
			return r, false
		}
	}
	return union(rs), len(rs) > 0
}

// scanned classifies the text with its scan.
func (j job) scanned(ctx context.Context, p *pgslow.Parser) sqlclass.Result {
	scan, err := p.Scan(ctx, j.sql)
	if err != nil || tooDeep(scan) {
		return sqlclass.Opaque()
	}
	return j.parsed(ctx, p)
}

func (j job) parsed(ctx context.Context, p *pgslow.Parser) sqlclass.Result {
	tree, err := p.Parse(ctx, j.sql)
	if err != nil {
		return sqlclass.Opaque()
	}
	return classes(tree)
}

// stoppable calls f with a parser of the stoppable form. A text that takes it
// over dearLimit or its memory is opaque and costs no other text anything.
func (j job) stoppable(f func(context.Context, *pgslow.Parser) sqlclass.Result) (r sqlclass.Result) {
	ok := dearPlaces.run(j.wait, j.person, func() {
		p, err := pgslow.New(j.ctx)
		if err != nil {
			r = sqlclass.Transient()
			return
		}
		defer p.Close()
		ctx, cancel := context.WithTimeout(j.ctx, dearLimit)
		defer cancel()
		r = f(ctx, p)
	})
	if !ok || j.ctx.Err() != nil {
		return sqlclass.Transient()
	}
	return r
}
