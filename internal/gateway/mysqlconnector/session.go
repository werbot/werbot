package mysqlconnector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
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

// errNotSent is the end of a session whose command did not reach the database:
// the command has no line in the query log.
var errNotSent = errors.New("mysql: command not sent")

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
	acct   dbLogin // the login of db
	gwID   uint32  // the id of the client's handshake, once registered for KILL
	dbName string  // the session's current database
	// dbUnknown: the database refused to tell the session's database
	// (SELECT DATABASE() in an XA transaction); dbName is the last one read
	dbUnknown bool
	status    uint16 // server status of the last OK or EOF of a reply
	unsafe    bool   // the database lexes texts unlike the classifier (Ruling G1)
	cmd       byte   // the client command being served (0 during the login)
	stmts     map[uint32]*stmt
	kept      int // bytes of the texts of stmts
	lim       *limiter
	// killing is closed when the kill of the last cut reply is done
	killing chan struct{}
	t0      time.Time
	buf     []byte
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
	c.lim = newLimiter(c.h, func() { c.startKill(ctx, c.acct, c.db.GetConnectionID()) })
	defer c.joinKill()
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
			_ = c.db.send(p) // the database ends its side
			return nil
		}
		if ctx.Err() != nil { // the database side is closed: no line in the query log
			return ctx.Err()
		}
		err = c.command(ctx, p)
		c.joinKill()
		if err != nil {
			return err
		}
		if c.buf = p[:0]; cap(p) > keepBuf {
			c.buf = nil
		}
	}
}

// check asks the Guard about op, opaque while the session lexes texts
// unlike the classifier; an obligation goes to approve.
func (c *session) check(ctx context.Context, op *dbproxy.Op) (dbproxy.Verdict, error) {
	op.Opaque = op.Opaque || c.unsafe
	v, err := c.g.Check(ctx, *op)
	if err == nil && !v.Allow && len(v.Obligations) > 0 {
		v = c.approve(ctx, *op, v)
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
	e.Decision = "deny"
	return c.errReply(e, mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", msg)
}

// errReply answers the client's command with the gateway's ERR and logs e
// with it.
func (c *session) errReply(e dbproxy.Entry, code uint16, state, msg string) error {
	e.Error = errText(code, state, msg)
	c.g.Log(e)
	if err := writeErr(c.cw, 1, code, state, msg); err != nil {
		return err
	}
	return c.cw.Flush()
}

// errText is an ERR as the querylog shows it.
func errText(code uint16, state, msg string) string {
	return strconv.Itoa(int(code)) + " (" + state + "): " + msg
}

// send writes the command p: a command starts its own sequence.
func (d *dbSide) send(p []byte) error {
	if err := writePacket(d.w, 0, p); err != nil {
		return err
	}
	return d.w.Flush()
}

// forward sends p to the database and relays its reply of kind, following
// the session's server status.
func (c *session) forward(p []byte, kind respKind, binary bool) (respInfo, error) {
	info, err := c.relayFrom(c.db, p, kind, binary, c.lim)
	if err == nil && info.ErrCode == 0 && (kind == respResult || kind == respSingle) {
		c.status = info.Status
	}
	if c.lim != nil && kind == respResult {
		c.lim.cols = info.Cols
	}
	return info, err
}

// relayFrom sends p to d and relays its reply of kind through the
// limiter l, the session's masking and filtering. A LOAD DATA LOCAL request
// is not relayed: the client reads ERR 1227 instead and the session ends.
// It is errNotSent when d is closed already or p does not go out whole.
func (c *session) relayFrom(d *dbSide, p []byte, kind respKind, binary bool, l *limiter) (respInfo, error) {
	if dbproxy.PeerClosed(d.nc) {
		c.goodbye(d, l)
		return respInfo{}, fmt.Errorf("%w: the database closed the connection", errNotSent)
	}
	if err := d.send(p); err != nil {
		return respInfo{}, fmt.Errorf("%w: %w", errNotSent, err)
	}
	info, err := relay(c.cw, d.r, kind, binary, l.reply(), l.textFn())
	if errors.Is(err, errLocalInfile) {
		_ = writeErr(c.cw, info.LastSeq+1, mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", err.Error())
		_ = c.cw.Flush()
	}
	return info, err
}

// goodbye answers the client's command with the ERR that d sent before it closed
// the connection, such as MySQL's 4031, if one waits. It waits a second at most.
func (c *session) goodbye(d *dbSide, l *limiter) {
	_ = d.nc.SetReadDeadline(time.Now().Add(time.Second))
	if b, err := d.r.Peek(5); err == nil && b[4] == mysql.ERR_HEADER {
		b[3] = 1 // the reply to a command; the database counted from 0
		_, _ = relay(c.cw, d.r, respSingle, false, nil, l.textFn())
	}
}

// logReply logs e with what the reply info of an operation started at
// start told; a database error without the credential. A command that was
// not sent has no line.
func (c *session) logReply(e dbproxy.Entry, info respInfo, err error, start time.Time) {
	if errors.Is(err, errNotSent) {
		return
	}
	e.Rows, e.Bytes, e.DurationUS = info.Rows, info.Bytes, time.Since(start).Microseconds()
	switch {
	case errors.Is(err, errLocalInfile):
		e.Error = err.Error()
	case info.ErrCode != 0:
		e.Error = c.s.Secret.Redact(errText(info.ErrCode, info.ErrState, info.ErrMsg))
	case err != nil && info.LastSeq == 0 && info.Rows == 0:
		e.Error = "mysql: no valid answer from the database"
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
		return v, c.refuse(e, dbproxy.DeniedText(v))
	}
	if v.ApprovalID != "" && c.h.Limits != nil {
		return v, c.agentWrite(ctx, p, op, v, e, start)
	}
	info, err := c.forward(p, rk, binary)
	c.logReply(e, info, err, start)
	return v, err
}

// relex reads the session's lexing state again, and its database (Ruling
// G21). A state the database refuses to show keeps the session unsafe.
func (c *session) relex() error {
	unsafe, db, err := c.db.lexing()
	c.unsafe = unsafe
	if err == nil {
		c.dbName, c.dbUnknown = db, false
	}
	if _, ok := errors.AsType[*mysql.MyError](err); ok {
		return nil
	}
	return err
}

// refreshDB reads the session's database from the database itself: its
// spelling is the one names match (Ruling G21). A database that refuses
// the read leaves it unknown: allowed_databases refuses texts until a read
// succeeds.
func (c *session) refreshDB() error {
	row, err := c.db.row("SELECT DATABASE()")
	if _, ok := errors.AsType[*mysql.MyError](err); ok {
		c.dbUnknown = true
		return nil
	}
	if err != nil {
		return err
	}
	c.dbName, c.dbUnknown = "", false
	if len(row) > 0 {
		c.dbName = row[0]
	}
	return nil
}
