package mysqlconnector

import (
	"context"
	"encoding/binary"
	"math"
	"strconv"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// Bounds of the prepared statements of one session (Ruling G23).
const (
	maxStmts    = 10000
	maxStmtText = 16 << 20
)

// stmt is a live prepared statement: its text, the database it was
// prepared in (it runs there whatever the session database is now), its
// parameter count, the parameter types last bound, the parameters sent
// as long data since the last execute, whether its text may change the
// lexing settings or the session database (MariaDB prepares USE) and, in a
// session with a row hook, the column types of its last execute's result
// set (its cursor's rows carry none).
type stmt struct {
	text, db   string
	params     int
	types      []byte
	long       []bool
	lexes, use bool
	cols       []byte
}

// stmtName is the Guard's name of statement id.
func stmtName(id uint32) string { return strconv.FormatUint(uint64(id), 10) }

// live is the live statement id; 0xFFFFFFFF, which MariaDB reads as the
// last prepared statement, is never one (Ruling G10).
func (c *session) live(id uint32) *stmt {
	if id == math.MaxUint32 {
		return nil
	}
	return c.stmts[id]
}

// roomFor reports whether one more statement of text stays within the bounds.
func (c *session) roomFor(text string) bool {
	return len(c.stmts) < maxStmts && c.kept+len(text) <= maxStmtText
}

// unknown refuses a command of kind for a statement id the session does not have.
func (c *session) unknown(kind string, id uint32) error {
	e := c.entry(kind, dbproxy.Op{Statement: stmtName(id)}, dbproxy.Verdict{}, time.Now())
	return c.refuse(e, "werbot: unknown statement "+stmtName(id))
}

// prepare checks a COM_STMT_PREPARE without a name: the database numbers
// the statement in its reply, and the Guard names it then (Ruling C8).
func (c *session) prepare(ctx context.Context, p []byte) error {
	start := time.Now()
	text := string(p[1:])
	op := dbproxy.Op{Kind: "parse", Text: text, DB: c.dbName}
	if !c.roomFor(text) {
		e := c.entry("parse", op, dbproxy.Verdict{}, start)
		e.Decision = "deny"
		return c.errReply(e, mysql.ER_MAX_PREPARED_STMT_COUNT_REACHED, "42000", "werbot: too many prepared statements")
	}
	sc, refusal := c.databases(text)
	if refusal != "" {
		return c.refuse(c.entry("parse", op, dbproxy.Verdict{}, start), refusal)
	}
	v, err := c.check(ctx, &op)
	if err != nil {
		return err
	}
	e := c.entry("parse", op, v, start)
	if !v.Allow {
		c.g.Forget("")
		return c.refuse(e, dbproxy.DeniedText(v))
	}
	info, err := c.forward(p, respPrepare, false)
	if err == nil && info.ErrCode == 0 {
		e.Statement = stmtName(info.StmtID)
		c.keep(info.StmtID, &stmt{text: text, db: op.DB, params: int(info.Params), lexes: lexes(text), use: sc.use})
		c.g.Name(e.Statement)
	} else {
		c.g.Forget("")
	}
	c.logReply(e, info, err, start)
	return err
}

// keep adds statement id.
func (c *session) keep(id uint32, st *stmt) {
	c.drop(id)
	c.stmts[id] = st
	c.kept += len(st.text)
}

// drop forgets statement id.
func (c *session) drop(id uint32) {
	if st := c.stmts[id]; st != nil {
		c.kept -= len(st.text)
		delete(c.stmts, id)
		c.g.Forget(stmtName(id))
	}
}

// stmtOf is the statement of a COM_STMT_* command p, nil when unknown; p
// must hold the id.
func (c *session) stmtOf(p []byte) (uint32, *stmt) {
	id := binary.LittleEndian.Uint32(p[1:5])
	return id, c.live(id)
}

// execute checks a COM_STMT_EXECUTE as its statement's text with the
// parameters it binds.
func (c *session) execute(ctx context.Context, p []byte) error {
	if len(p) < 10 { // id, flags, iteration count
		return errMalformed
	}
	id, st := c.stmtOf(p)
	if st == nil {
		return c.unknown("execute", id)
	}
	op, types := executeOp(id, st.text, st.db, p[10:], st.params, st.types, st.long)
	v, err := c.run(ctx, "execute", op, p, respResult, true)
	if err != nil || !v.Allow { // the database never saw it: it keeps the types and the long data
		return err
	}
	st.types = types
	clear(st.long) // the database drops long data at an execute
	if c.lim != nil {
		st.cols = c.lim.types
	}
	return c.follow(st.lexes, st.use, v)
}

// longData relays the long data of a parameter of a known statement; the
// command has no reply, so one for an unknown statement is dropped.
func (c *session) longData(_ context.Context, p []byte) error {
	if len(p) < 7 {
		return errMalformed
	}
	_, st := c.stmtOf(p)
	if st == nil {
		return nil
	}
	if i := int(binary.LittleEndian.Uint16(p[5:7])); i < st.params {
		if st.long == nil {
			st.long = make([]bool, st.params)
		}
		st.long[i] = true
	}
	return c.db.send(p)
}

// closeStmt relays COM_STMT_CLOSE of a known statement and forgets it; the
// command has no reply.
func (c *session) closeStmt(_ context.Context, p []byte) error {
	if len(p) < 5 {
		return errMalformed
	}
	id, st := c.stmtOf(p)
	if st == nil {
		return nil
	}
	c.drop(id)
	return c.db.send(p)
}

// resetStmt relays COM_STMT_RESET: the statement's long data is dropped.
func (c *session) resetStmt(_ context.Context, p []byte) error {
	if len(p) < 5 {
		return errMalformed
	}
	id, st := c.stmtOf(p)
	if st == nil {
		return c.unknown("command", id)
	}
	info, err := c.forward(p, respSingle, false)
	if err == nil && info.ErrCode == 0 {
		clear(st.long)
	}
	return err
}

// fetch relays the rows a COM_STMT_FETCH asks of a cursor.
func (c *session) fetch(_ context.Context, p []byte) error {
	if len(p) < 9 {
		return errMalformed
	}
	id, st := c.stmtOf(p)
	if st == nil {
		return c.unknown("command", id)
	}
	if c.lim != nil {
		c.lim.types = st.cols
	}
	_, err := c.forward(p, respRows, true)
	return err
}
