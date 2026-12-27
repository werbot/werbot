package pgconnector

import (
	"cmp"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// pops maps a reply to the queued message it completes without a line:
// ParseComplete, BindComplete, CloseComplete, and the end of a Describe.
var pops = [256]byte{'1': 'P', '2': 'B', '3': 'C', 'T': 'D', 'n': 'D'}

// reply applies a reply to the head of the queue; body is nil when unread.
func (d *dbSide) reply(typ byte, body []byte) {
	it := d.head()
	switch {
	case it == nil:
	case pops[typ] != 0:
		if it.kind == pops[typ] {
			it.answered(nameMade)
			d.pop()
		}
	case typ == 'C':
		d.endCopy()
		d.complete(it, body)
	case typ == 'I' || typ == 's': // EmptyQueryResponse, PortalSuspended
		if it.kind == 'E' {
			d.finish(it)
		}
	case typ == 'E':
		d.failed(it, body)
	case typ == 'Z':
		d.ready(body)
	}
}

// complete applies a CommandComplete: it ends an Execute; a simple query
// adds the rows of each of its statements. SQL PREPARE, DEALLOCATE and
// DISCARD make the client side forget the named statements.
func (d *dbSide) complete(it *item, body []byte) {
	if renamed(body) {
		d.resets.Add(1)
	}
	switch it.kind {
	case 'E':
		it.tagRows = tagRows(body)
		d.finish(it)
	case 'Q':
		it.tagRows += tagRows(body)
	}
}

// failed applies an ErrorResponse: a query keeps the first error until
// ReadyForQuery; a failed Sync (a deferred check at the implicit commit) is
// an execute line of its own; a failed Parse, Bind or Execute is logged now,
// and the database skips every message up to the next Sync.
func (d *dbSide) failed(it *item, body []byte) {
	text := d.errorText(body)
	d.endCopy()
	switch it.kind {
	case 'Q', 'F':
		if it.err == "" {
			it.err = text
		}
	case 'S':
		d.logSent(it, dbproxy.Entry{T: time.Since(d.sess.t0), Kind: "execute", DB: d.sess.db, Error: text})
	default: // Parse, Bind, Execute, Describe, Close
		d.q.skip.Store(true)
		it.err, it.log = text, it.kind != 'D' && it.kind != 'C'
		it.answered(nameFailed)
		d.finish(it)
	}
}

// endCopy ends the COPY FROM STDIN of the head: the Syncs the database read
// in it get no reply.
func (d *dbSide) endCopy() {
	if d.copyIn {
		d.copyIn = false
		d.q.copied()
	}
}

// ready applies a ReadyForQuery with body: it ends the cycle up to the Sync,
// query or function call it answers. After an extended-protocol error it
// answers the Sync: the messages before it, queries too, never ran and get
// no line (a Parse or Bind among them failed), and a denial among them is
// not sent; the replies after the Sync are the next cycle's.
func (d *dbSide) ready(body []byte) {
	if len(body) == 1 {
		d.out.status = body[0]
	}
	for it := d.head(); it != nil; it = d.head() {
		query := (it.kind == 'Q' || it.kind == 'F') && !d.q.skip.Load()
		if query {
			d.log(it) // before pop sends what waits behind it
		}
		end := query || it.kind == 'S'
		if end {
			d.q.skip.Store(false)
		}
		it.answered(nameFailed)
		d.pop()
		if end {
			return
		}
	}
	d.q.skip.Store(false)
}

func (d *dbSide) head() *item {
	if d.cur == nil {
		d.cur = d.q.peek()
	}
	return d.cur
}

// pop drops the head, then sends the synthetic replies now at the head and
// logs their lines; the client never sees a denial within an extended batch
// the database skips.
func (d *dbSide) pop() {
	d.q.pop()
	d.cur = nil
	for it := d.q.peek(); it != nil && it.kind == 'x'; it = d.q.peek() {
		d.q.pop()
		if it.log {
			d.g.Log(it.entry)
		}
		if !d.q.skip.Load() {
			_, _ = d.w.Write(it.reply(d.out.status)) // an error stays in w for the flush
		}
	}
}

// finish logs it when its end is a line and pops it.
func (d *dbSide) finish(it *item) {
	if it.log {
		d.log(it)
	}
	d.pop()
}

func (d *dbSide) log(it *item) { d.logSent(it, it.line()) }

// logSent logs e, the line of it, unless the database did not take the message.
func (d *dbSide) logSent(it *item, e dbproxy.Entry) {
	if d.in.Took(it.end) {
		d.g.Log(e)
	}
}

// unanswered logs, once both directions are over, what still waits for its
// reply: a denial as it is, an operation with dbproxy.NoReply unless the
// database told an error before. What the database skips after a failed
// extended message gets no line, as in ready; nor does what did not go out
// whole, for nothing is on its way any more.
func (d *dbSide) unanswered() {
	sent := d.in.Sent()
	for _, it := range d.q.items {
		switch {
		case it.kind == 'S':
			d.q.skip.Store(false)
		case !it.log:
		case it.kind == 'x':
			d.g.Log(it.entry)
		case !d.q.skip.Load() && it.end <= sent:
			it.err = cmp.Or(it.err, dbproxy.NoReply)
			d.log(it)
		}
	}
}

// errorText is the logged text of an ErrorResponse without the session credential.
func (d *dbSide) errorText(body []byte) string {
	return d.sess.secret.Redact(errorLine(&d.er, body))
}

// errorLine is the logged text of an ErrorResponse body decoded with e:
// SQLSTATE and message.
func errorLine(e *pgproto3.ErrorResponse, body []byte) string {
	if body == nil || e.Decode(body) != nil {
		return "unreadable error"
	}
	return e.Code + ": " + e.Message
}
