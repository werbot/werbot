package pgconnector

import (
	"bufio"
	"io"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// dbSide forwards database replies to the client. It reads only headers, and
// the bodies of CommandComplete, ErrorResponse, ReadyForQuery,
// ParameterStatus and NoticeResponse (and in a masked session of
// NotificationResponse and FunctionCallResponse); DataRow, CopyData and the
// rest pass through. Replies close
// the queued items; a finished operation becomes its querylog line; a
// synthetic reply queued behind them goes to the client in their place.
type dbSide struct {
	r      *bufio.Reader // the database connection
	w      *bufio.Writer // to the client: out.w, written under out.mu
	out    *clientWriter
	in     *gateway.Input // of the client side
	lex    *lexing
	resets *atomic.Uint64 // of the client side: SQL PREPARE, DEALLOCATE and DISCARD that ran
	lr     io.LimitedReader
	q      *queue
	g      *dbproxy.Guard
	sess   sessionLog
	lim    *limiter   // nil: rows stream through untouched
	result *rowDesc   // under an output filter: the rows of the running query
	copy   *copyGuard // nil: COPY runs (no NoBulkCopy)
	cur    *item      // the head of q once looked up
	copyIn bool       // cur runs a COPY FROM STDIN
	skip   bool       // an extended message failed: the database skips to the next Sync
	buf    []byte
	er     pgproto3.ErrorResponse
}

// next forwards one reply.
func (d *dbSide) next() error {
	typ, n, err := readHeader(d.r)
	if err != nil {
		return err
	}
	return d.relay(typ, n)
}

// relay forwards a reply of n body bytes whole under the client lock; the
// client gets the buffer once the database has nothing more pending.
func (d *dbSide) relay(typ byte, n int) error {
	d.out.mu.Lock()
	defer d.out.mu.Unlock()
	var err error
	switch {
	case d.copy != nil && d.copy.takes(typ):
		err = d.copy.reply(d, typ, n)
	case d.lim != nil:
		err = d.limited(typ, n)
	default:
		err = d.forward(typ, n)
	}
	if err != nil {
		return err
	}
	if d.r.Buffered() == 0 {
		return d.w.Flush()
	}
	return nil
}

// forward forwards a reply of n body bytes; one that carries texts a
// session filters or masks goes through text.
func (d *dbSide) forward(typ byte, n int) error {
	if typ == 'N' || (d.masks() && strings.IndexByte("EAV", typ) >= 0) {
		return d.text(typ, n)
	}
	if err := d.header(typ, n); err != nil {
		return err
	}
	return d.message(typ, n)
}

// header writes the header of a reply of n body bytes.
func (d *dbSide) header(typ byte, n int) error {
	var h [5]byte
	_, err := d.w.Write(appendHeader(h[:0], typ, n))
	return err
}

// message forwards the body of a reply and applies it to the queue.
func (d *dbSide) message(typ byte, n int) error {
	switch typ {
	case 'D', 'd': // DataRow, CopyData
		d.count(typ, n)
	case 'C', 'E', 'Z', 'S':
		if n <= maxReply {
			return d.parsed(typ, n)
		}
	case 'G': // CopyInResponse
		d.copyIn = true
	}
	if err := pass(d.w, &d.lr, d.r, n); err != nil {
		return err
	}
	d.reply(typ, nil)
	return nil
}

// count adds a DataRow or CopyData of n bytes to the head's querylog line.
func (d *dbSide) count(typ byte, n int) {
	if it := d.head(); it != nil {
		it.bytes += int64(n)
		if typ == 'D' {
			it.dataRows++
		}
	}
}

// parsed forwards a reply read whole and applies it.
func (d *dbSide) parsed(typ byte, n int) error {
	body, err := d.read(n)
	if err != nil {
		return err
	}
	if _, err := d.w.Write(body); err != nil {
		return err
	}
	if typ == 'S' {
		d.lex.status(body)
	}
	d.reply(typ, body)
	return nil
}

// read reads the next n body bytes into d.buf, which a large body does not
// keep past its message.
func (d *dbSide) read(n int) ([]byte, error) {
	if cap(d.buf) < n {
		d.buf = make([]byte, n)
	}
	body := d.buf[:n]
	if cap(d.buf) > keepBuf {
		d.buf = nil
	}
	_, err := io.ReadFull(d.r, body)
	return body, err
}
