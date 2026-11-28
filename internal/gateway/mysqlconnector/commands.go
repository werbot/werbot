package mysqlconnector

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// handler handles one client command p (p[0] is the command).
type handler func(c *session, ctx context.Context, p []byte) error

// commands are the client commands the gateway serves; every other one is
// refused (replication, COM_CHANGE_USER, legacy commands, …).
var commands = [256]handler{
	mysql.COM_INIT_DB:             (*session).initDB,
	mysql.COM_QUERY:               (*session).query,
	mysql.COM_FIELD_LIST:          (*session).fieldList,
	mysql.COM_PROCESS_KILL:        (*session).processKill,
	mysql.COM_PING:                (*session).passThrough,
	mysql.COM_STATISTICS:          (*session).passThrough,
	mysql.COM_SET_OPTION:          (*session).passThrough,
	mysql.COM_STMT_PREPARE:        (*session).prepare,
	mysql.COM_STMT_EXECUTE:        (*session).execute,
	mysql.COM_STMT_SEND_LONG_DATA: (*session).longData,
	mysql.COM_STMT_CLOSE:          (*session).closeStmt,
	mysql.COM_STMT_RESET:          (*session).resetStmt,
	mysql.COM_STMT_FETCH:          (*session).fetch,
	mysql.COM_RESET_CONNECTION:    (*session).resetConnection,
	mysql.COM_CHANGE_USER:         (*session).changeUser,
}

// commandNames name the commands a refusal can name; another one shows as
// its code.
var commandNames = map[byte]string{
	mysql.COM_SLEEP: "COM_SLEEP", mysql.COM_CREATE_DB: "COM_CREATE_DB", mysql.COM_DROP_DB: "COM_DROP_DB",
	mysql.COM_REFRESH: "COM_REFRESH", mysql.COM_SHUTDOWN: "COM_SHUTDOWN", mysql.COM_PROCESS_INFO: "COM_PROCESS_INFO",
	mysql.COM_CONNECT: "COM_CONNECT", mysql.COM_DEBUG: "COM_DEBUG", mysql.COM_TIME: "COM_TIME",
	mysql.COM_DELAYED_INSERT: "COM_DELAYED_INSERT", mysql.COM_CHANGE_USER: "COM_CHANGE_USER",
	mysql.COM_BINLOG_DUMP: "COM_BINLOG_DUMP", mysql.COM_TABLE_DUMP: "COM_TABLE_DUMP",
	mysql.COM_CONNECT_OUT: "COM_CONNECT_OUT", mysql.COM_REGISTER_SLAVE: "COM_REGISTER_SLAVE",
	mysql.COM_DAEMON: "COM_DAEMON", mysql.COM_BINLOG_DUMP_GTID: "COM_BINLOG_DUMP_GTID",
	mysql.COM_RESET_CONNECTION: "COM_RESET_CONNECTION", 0x20: "COM_CLONE", 0xfa: "COM_STMT_BULK_EXECUTE",
}

// command handles the client command p.
func (c *session) command(ctx context.Context, p []byte) error {
	c.cmd = p[0]
	if h := commands[p[0]]; h != nil {
		return h(c, ctx, p)
	}
	return c.refuseCommand(p[0])
}

// refuseCommand refuses the client command cmd; the session goes on.
func (c *session) refuseCommand(cmd byte) error {
	name, ok := commandNames[cmd]
	if !ok {
		name = fmt.Sprintf("0x%02x", cmd)
	}
	e := dbproxy.Entry{T: time.Since(c.t0), Kind: "command", Text: name, DB: c.dbName}
	return c.refuse(e, "werbot: command "+name+" is not allowed")
}

// changeUser refuses COM_CHANGE_USER and ends the session: its login would
// replace the gateway's.
func (c *session) changeUser(_ context.Context, p []byte) error {
	if err := c.refuseCommand(p[0]); err != nil {
		return err
	}
	return fmt.Errorf("%w: command COM_CHANGE_USER", gateway.ErrDenied)
}

// passThrough relays a command that touches no data (COM_PING,
// COM_STATISTICS, COM_SET_OPTION); it is no querylog line.
func (c *session) passThrough(_ context.Context, p []byte) error {
	_, err := c.forward(p, respSingle, false)
	return err
}

// query runs the text of a COM_QUERY.
func (c *session) query(ctx context.Context, p []byte) error {
	text, refusal, cancel := c.killText(string(p[1:]))
	if text != string(p[1:]) {
		p = append([]byte{mysql.COM_QUERY}, text...)
	}
	op := dbproxy.Op{Kind: "query", Text: text, DB: c.dbName}
	var sc textScan
	if refusal == "" {
		sc, refusal = c.databases(text)
	}
	if refusal != "" {
		return c.refuse(c.entry("query", op, dbproxy.Verdict{}, time.Now()), refusal)
	}
	v, err := c.run(ctx, "query", op, p, respResult, false)
	if err != nil || !v.Allow {
		return err
	}
	if cancel != nil {
		cancel()
	}
	return c.follow(lexes(text) || sc.opaque, sc.use, v)
}

// follow reads again what an operation v allowed may have changed of the
// session: the lexing state (see mayRelex), and the database after a text
// that may change it (use) or one the classifier did not understand. The
// KILL QUERY of a cut reply ends first: it must not land on these reads
// (Ruling G4); the client already read the cut reply.
func (c *session) follow(words, use bool, v dbproxy.Verdict) error {
	c.joinKill()
	if err := c.mayRelex(words, v); err != nil {
		return err
	}
	if use || opaque(v) {
		return c.refreshDB()
	}
	return nil
}

// lexingWords are the words of a text that may change the settings the
// database lexes texts with (Ruling G1; CHARSET is a synonym of CHARACTER SET).
var lexingWords = []string{"sql_mode", "names", "character", "charset"}

// lexes reports a text with a lexing word.
func lexes(text string) bool {
	return slices.ContainsFunc(lexingWords, func(w string) bool { return containsFold(text, w) })
}

// mayRelex reads the lexing state again after an operation v allowed whose
// text may have changed it: one with a lexing word (words), or one the
// classifier did not understand (an EXECUTE of a SQL prepared SET, a CALL).
func (c *session) mayRelex(words bool, v dbproxy.Verdict) error {
	if words || (!c.unsafe && opaque(v)) {
		return c.relex()
	}
	return nil
}

// opaque reports a verdict on a text the classifier did not understand.
func opaque(v dbproxy.Verdict) bool { return slices.Contains(v.Classes, string(shellclass.Opaque)) }

// processKill runs COM_PROCESS_KILL as the text it means; the database gets
// that text.
func (c *session) processKill(ctx context.Context, p []byte) error {
	if len(p) < 5 {
		return errMalformed
	}
	text := "KILL CONNECTION " + strconv.FormatUint(uint64(binary.LittleEndian.Uint32(p[1:5])), 10)
	return c.query(ctx, append([]byte{mysql.COM_QUERY}, text...))
}

// initDB changes the session database by name, then reads its name back.
func (c *session) initDB(ctx context.Context, p []byte) error {
	start := time.Now()
	op, v, refusal, err := c.use(ctx, string(p[1:]))
	if err != nil {
		return err
	}
	e := c.entry("command", op, v, start)
	if refusal != "" {
		return c.refuse(e, refusal)
	}
	info, err := c.forward(p, respSingle, false)
	c.logReply(e, info, err, start)
	if err != nil || info.ErrCode != 0 {
		return err
	}
	return c.refreshDB()
}

// fieldList checks COM_FIELD_LIST as the SHOW COLUMNS it means.
func (c *session) fieldList(ctx context.Context, p []byte) error {
	table, _, _ := bytes.Cut(p[1:], []byte{0})
	op := dbproxy.Op{Kind: "query", Text: "SHOW COLUMNS FROM " + quoteIdent(string(table)), DB: c.dbName}
	_, err := c.run(ctx, "command", op, p, respFields, false)
	return err
}

// resetConnection relays a person's COM_RESET_CONNECTION: the database
// drops its statements and session settings, so the gateway forgets the
// statements and reads the lexing state again (Ruling G8). An agent never
// resets its read-only session.
func (c *session) resetConnection(_ context.Context, p []byte) error {
	if c.h.Limits != nil {
		return c.refuseCommand(p[0])
	}
	info, err := c.forward(p, respSingle, false)
	if err != nil || info.ErrCode != 0 {
		return err
	}
	for id := range c.stmts {
		c.g.Forget(stmtName(id))
	}
	clear(c.stmts)
	c.kept = 0
	return c.relex()
}
