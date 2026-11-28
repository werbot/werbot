package mysqlconnector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// keepBuf is the largest command buffer the loop keeps for the next command.
const keepBuf = 1 << 20

// session is one client session after the login: the client's stream, the
// database side and what the gateway follows of the database's session
// state. One goroutine runs it.
type session struct {
	s      *gateway.Session
	cfg    *mysqlv1.Config
	h      gateway.SessionHooks
	g      *dbproxy.Guard
	cr     *bufio.Reader // the client
	cw     *bufio.Writer
	db     *dbSide
	dbName string // the session's current database
	unsafe bool   // the database lexes texts unlike the classifier (Ruling G1)
	stmts  map[uint32]*stmt
	kept   int // bytes of the texts of stmts
	t0     time.Time
	buf    []byte
}

func newSession(s *gateway.Session, cfg *mysqlv1.Config, h gateway.SessionHooks, g *dbproxy.Guard) *session {
	return &session{s: s, cfg: cfg, h: h, g: g, stmts: map[uint32]*stmt{}, t0: time.Now(),
		cr: bufio.NewReaderSize(s.Stream, bufSize), cw: bufio.NewWriterSize(s.Stream, bufSize)}
}

// loop reads the client's commands one at a time, each whole, and answers
// each before it reads the next: the protocol is request and reply. It ends
// at COM_QUIT or when the client leaves (nil), or with the error that ended
// the session.
func (c *session) loop(ctx context.Context) error {
	for {
		_, p, err := readPacket(c.cr, c.buf)
		switch {
		case errors.Is(err, errPacketTooLarge):
			_ = writeErr(c.cw, 1, mysql.ER_NET_PACKET_TOO_LARGE, "08S01", err.Error())
			_ = c.cw.Flush()
			return err
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		case len(p) == 0:
			return errMalformed
		case p[0] == mysql.COM_QUIT:
			_ = c.send(p) // the database ends its side
			return nil
		}
		if err := c.command(ctx, p); err != nil {
			return err
		}
		if c.buf = p[:0]; cap(p) > keepBuf {
			c.buf = nil
		}
	}
}

// check asks the Guard about op, opaque while the session lexes texts
// unlike the classifier.
func (c *session) check(ctx context.Context, op *dbproxy.Op) (dbproxy.Verdict, error) {
	op.Opaque = op.Opaque || c.unsafe
	v, err := c.g.Check(ctx, *op)
	if err == nil && !v.Allow && len(v.Obligations) > 0 {
		// ponytail: retry approvals are not wired into the loop yet; an
		// operation that needs one is refused.
		v = dbproxy.Refused(v, "approval unavailable, try again later")
	}
	return v, err
}

// entry is the querylog line of kind of op as v decided it, started at start.
func (c *session) entry(kind string, op dbproxy.Op, v dbproxy.Verdict, start time.Time) dbproxy.Entry {
	e := dbproxy.Entry{T: start.Sub(c.t0), Kind: kind, Text: dbproxy.LogText(op.Text), Statement: op.Statement, DB: op.DB,
		Classes: v.Classes, Tables: v.Tables, Decision: "allow", PolicyIDs: v.PolicyIDs}
	if c.cfg.GetRecordParams() {
		e.Params = op.Params
	}
	return e
}

// refuse answers the client's command with the gateway's ERR 1227 42000
// msg and logs e as denied; the session goes on.
func (c *session) refuse(e dbproxy.Entry, msg string) error {
	return c.refuseCode(e, mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, msg)
}

func (c *session) refuseCode(e dbproxy.Entry, code uint16, msg string) error {
	e.Decision, e.Error = "deny", errText(code, "42000", msg)
	c.g.Log(e)
	if err := writeErr(c.cw, 1, code, "42000", msg); err != nil {
		return err
	}
	return c.cw.Flush()
}

// deniedText is the client's text of an operation the Guard denied.
func deniedText(v dbproxy.Verdict) string { return "werbot: query denied: " + v.Message }

// errText is an ERR as the querylog shows it.
func errText(code uint16, state, msg string) string {
	return strconv.Itoa(int(code)) + " (" + state + "): " + msg
}

// send writes the client's command p to the database: a command starts its
// own sequence.
func (c *session) send(p []byte) error {
	if err := writePacket(c.db.w, 0, p); err != nil {
		return err
	}
	return c.db.w.Flush()
}

// forward sends p and relays the database's reply of kind. A LOAD DATA
// LOCAL request is not relayed: the client reads ERR 1227 instead and the
// session ends.
func (c *session) forward(p []byte, kind respKind, binary bool) (respInfo, error) {
	if err := c.send(p); err != nil {
		return respInfo{}, err
	}
	info, err := relay(c.cw, c.db.r, kind, binary, nil, nil)
	if errors.Is(err, errLocalInfile) {
		_ = writeErr(c.cw, info.LastSeq+1, mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", err.Error())
		_ = c.cw.Flush()
	}
	return info, err
}

// logReply logs e with what the reply info of an operation started at
// start told; a database error without the credential.
func (c *session) logReply(e dbproxy.Entry, info respInfo, err error, start time.Time) {
	e.Rows, e.Bytes, e.DurationUS = info.Rows, info.Bytes, time.Since(start).Microseconds()
	switch {
	case errors.Is(err, errLocalInfile):
		e.Error = err.Error()
	case info.ErrCode != 0:
		e.Error = c.s.Secret.Redact(errText(info.ErrCode, info.ErrState, info.ErrMsg))
	}
	c.g.Log(e)
}

// run checks op and, once allowed, sends the client's command p and relays
// the reply of kind; the querylog line of kind records either.
func (c *session) run(ctx context.Context, kind string, op dbproxy.Op, p []byte, rk respKind, binary bool) (dbproxy.Verdict, error) {
	start := time.Now()
	v, err := c.check(ctx, &op)
	if err != nil {
		return v, err
	}
	e := c.entry(kind, op, v, start)
	if !v.Allow {
		return v, c.refuse(e, deniedText(v))
	}
	info, err := c.forward(p, rk, binary)
	c.logReply(e, info, err, start)
	return v, err
}

// relex reads the session's lexing state again. A state the database
// refuses to show keeps the session unsafe.
func (c *session) relex() error {
	unsafe, err := c.db.lexingUnsafe()
	c.unsafe = unsafe
	if _, ok := errors.AsType[*mysql.MyError](err); ok {
		return nil
	}
	return err
}

// refreshDB reads the session's database from the database itself: its
// spelling is the one names match (Ruling G21).
func (c *session) refreshDB() error {
	row, err := c.db.row("SELECT DATABASE()")
	if err != nil {
		return err
	}
	c.dbName = ""
	if len(row) > 0 {
		c.dbName = row[0]
	}
	return nil
}
