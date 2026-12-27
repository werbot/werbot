package pgconnector

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// item is a client message that waits for its reply from the database.
// The client side fills it before the database can see the message; then
// only the database side touches it, but copyIn.
type item struct {
	kind  byte // the client message type: Q, P, B, E, F, C, D, S; c, f end a COPY IN; x a synthetic reply
	log   bool // its end is a querylog line
	ready bool // x: a ReadyForQuery follows synth (a simple query or function call)
	synth []byte
	entry dbproxy.Entry
	start time.Time
	end   int64         // the bytes sent to the database up to the end of the message; 0: it is not sent
	made  *atomic.Int32 // a Parse's or Bind's: the name it made
	// desc is what a filtered Describe's reply describes, or a filtered
	// Execute's portal; stmtDesc the Execute's statement (rowsDesc).
	desc, stmtDesc *rowDesc

	dataRows, tagRows, bytes int64        // DataRow count, CommandComplete rows, data bytes
	copyIn                   atomic.Int64 // COPY FROM bytes the client sent
	err                      string
	size                     int // of its line while it waits, up to maxWaiting in all
	kept                     int // of the texts of one without a line, up to maxKept in all
}

// answered stores the database's answer to the Parse or Bind of it in the
// name it made.
func (it *item) answered(state int32) {
	if it.made != nil {
		it.made.Store(state)
	}
}

// line is the querylog line of a finished item.
func (it *item) line() dbproxy.Entry {
	e := it.entry
	e.Rows = max(it.dataRows, it.tagRows)
	e.Bytes = it.bytes + it.copyIn.Load()
	e.DurationUS = time.Since(it.start).Microseconds()
	e.Error = it.err
	return e
}

// lineRest is about how much of a querylog line is not text of the operation.
const lineRest = 200

// lineSize is about the length of its line in the querylog, 0 without one.
func (it *item) lineSize() int {
	if !it.log {
		return 0
	}
	e := &it.entry
	n := lineRest + lineBytes(e.Text) + lineBytes(e.Statement) + lineBytes(e.DB) + lineBytes(e.Error)
	for _, vs := range [][]string{e.Params, e.Tables, e.PolicyIDs} {
		for _, v := range vs {
			n += lineBytes(v) + len(`"",`)
		}
	}
	return n
}

// keptSize is the length of what a Parse or a Bind keeps for the line it gets
// when it fails: the text of a Bind is its statement's.
func (it *item) keptSize() int {
	if it.log {
		return 0
	}
	n := len(it.entry.Statement)
	if it.kind == 'P' {
		n += len(it.entry.Text)
	}
	for _, v := range it.entry.Params {
		n += len(v)
	}
	return n
}

// lineBytes is at least the length of s in JSON, without the quotes.
func lineBytes(s string) int {
	n := len(s)
	for _, r := range s {
		switch r {
		case '"', '\\':
			n++
		case '<', '>', '&', '\u2028', '\u2029', utf8.RuneError:
			n += len(`\u0000`) - 1
		default:
			if r < ' ' {
				n += len(`\u0000`) - 1
			}
		}
	}
	return n
}

// copyEnd reports whether kind is a CopyDone or CopyFail: no reply of its
// own, it bounds the Syncs the database ignores in COPY IN mode.
func copyEnd(kind byte) bool { return kind == 'c' || kind == 'f' }

// reply is the synthetic reply of an x item: synth, then a ReadyForQuery
// with status when it answers a simple query or function call.
func (it *item) reply(status byte) []byte {
	if !it.ready {
		return it.synth
	}
	b, _ := (&pgproto3.ReadyForQuery{TxStatus: status}).Encode(slices.Clip(it.synth))
	return b
}

// queue holds the items in the order the database answers them. The client
// side pushes an item before it writes the message, the database side pops.
// idle, when set, is closed once no item waits; freed gets a value when one
// is dropped, unless it holds one.
type queue struct {
	mu    sync.Mutex
	items []*item
	size  int // of the lines of items
	kept  int // of the texts of items without a line
	idle  chan struct{}
	freed chan struct{}
	skip  atomic.Bool // an extended message failed: the database skips to the next Sync
}

// newQueue is an empty queue; its freed keeps a value for a client side that
// has looked and does not wait yet.
func newQueue() *queue { return &queue{freed: make(chan struct{}, 1)} }

// waitIdle waits until no item waits for a reply.
func (q *queue) waitIdle(ctx context.Context) error {
	q.mu.Lock()
	if q.front() == nil {
		q.mu.Unlock()
		return nil
	}
	if q.idle == nil {
		q.idle = make(chan struct{})
	}
	idle := q.idle
	q.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// drop removes the first item; q.mu is held.
func (q *queue) drop() {
	q.size -= q.items[0].size
	q.kept -= q.items[0].kept
	q.items[0] = nil
	q.items = q.items[1:]
	select {
	case q.freed <- struct{}{}:
	default:
	}
	if len(q.items) == 0 && q.idle != nil {
		close(q.idle)
		q.idle = nil
	}
}

// full is the limit it does not fit into: more than maxPending waiting items
// is errPending, more than maxWaiting bytes of their lines errWaiting, more
// than maxKept bytes of the texts of those without a line errKept.
func (q *queue) full(it *item) error {
	it.size, it.kept = it.lineSize(), it.keptSize()
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case len(q.items) >= maxPending:
		return errPending
	case q.size+it.size > maxWaiting:
		return errWaiting
	case q.kept+it.kept > maxKept:
		return errKept
	}
	return nil
}

// push adds it, which the client side found to fit (full).
func (q *queue) push(it *item) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.size += it.size
	q.kept += it.kept
	q.items = append(q.items, it)
}

// peek is the first item that waits for a reply, nil when none does; a
// CopyDone or CopyFail in front is passed and dropped.
func (q *queue) peek() *item {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.front()
}

// front is peek with q.mu held.
func (q *queue) front() *item {
	for len(q.items) > 0 && copyEnd(q.items[0].kind) {
		q.drop()
	}
	if len(q.items) == 0 {
		return nil
	}
	return q.items[0]
}

// copied drops what the database read without a reply in the COPY IN mode of
// the first item: the Syncs after it, up to and with the CopyDone or CopyFail.
// ponytail: after a data error the database leaves COPY IN mode mid-stream; a
// Sync sent between two CopyData past that point gets a reply but is dropped
// here, shifting later replies. Clients send Sync only around the copy data.
func (q *queue) copied() {
	q.mu.Lock()
	defer q.mu.Unlock()
	i := 1
	for i < len(q.items) && q.items[i].kind == 'S' {
		i++
	}
	if i < len(q.items) && copyEnd(q.items[i].kind) {
		i++
	}
	q.items = slices.Delete(q.items, 1, i)
}

// pop drops the first item; the caller saw it through peek.
func (q *queue) pop() {
	q.mu.Lock()
	q.drop()
	q.mu.Unlock()
}

// paramCap is the most of one value bindParams copies: a longer value is past
// dbproxy.MaxLogParams on its own, so LogParams cuts it anyway.
const paramCap = dbproxy.MaxLogParams + 1

// bindParams are the displayed values of b's parameters, cut by
// dbproxy.LogParams: NULL as \N, binary as \x<hex>, text that is not valid
// UTF-8 (a client encoding such as LATIN1) as \X<hex>, other text as is,
// but a text that starts with a backslash gets one more in front, so no two
// values display the same.
func bindParams(b *pgproto3.Bind) []string {
	if len(b.Parameters) == 0 {
		return nil
	}
	out := make([]string, len(b.Parameters))
	for i, p := range b.Parameters {
		switch {
		case p == nil:
			out[i] = `\N`
		case binaryParam(b.ParameterFormatCodes, i):
			out[i] = `\x` + hex.EncodeToString(p[:min(len(p), paramCap/2)])
		case !utf8.Valid(p):
			out[i] = `\X` + hex.EncodeToString(p[:min(len(p), paramCap/2)])
		case len(p) > 0 && p[0] == '\\':
			out[i] = `\` + string(p[:min(len(p), paramCap)])
		default:
			out[i] = string(p[:min(len(p), paramCap)])
		}
	}
	return dbproxy.LogParams(out)
}

// binaryParam reports whether parameter i is in binary format: no codes mean
// text, one code applies to all.
func binaryParam(formats []int16, i int) bool {
	if len(formats) == 1 {
		return formats[0] == 1
	}
	return i < len(formats) && formats[i] == 1
}

// tagRows is the row count that ends a CommandComplete tag ("SELECT 5",
// "INSERT 0 5", "COPY 10000"); 0 when the tag has none.
func tagRows(body []byte) int64 {
	tag := bytes.TrimRight(body, "\x00")
	var n int64
	for _, ch := range tag[bytes.LastIndexByte(tag, ' ')+1:] {
		if ch < '0' || ch > '9' {
			return 0
		}
		n = n*10 + int64(ch-'0')
	}
	return n
}
