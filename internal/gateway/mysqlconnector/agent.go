package mysqlconnector

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"strconv"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// limiter is the row hook of a session whose replies are masked (h.Mask)
// or bounded (an agent's limits): it masks the values of every row and,
// for an agent, cuts a reply at the first row past MaxRows or past
// MaxResultBytes (counted as sent, after masking), then starts the KILL
// QUERY of the statement whose reply it cut. A person without masking has
// none: the replies stream through untouched.
type limiter struct {
	mask        func([]byte) []byte
	limits      *gateway.AgentLimits
	kill        func() // starts the KILL QUERY of the cut statement
	rows, bytes int64  // sent in the current reply
	// types are the column types of the last result set a reply announced;
	// a COM_STMT_FETCH reply, which announces none, uses its statement's
	types []byte
	hook  rowHook
}

func newLimiter(h gateway.SessionHooks, kill func()) *limiter {
	if h.Limits == nil && h.Mask == nil {
		return nil
	}
	l := &limiter{mask: h.Mask, limits: h.Limits, kill: kill}
	l.hook = l.row
	return l
}

// reply is the hook of the next reply, its counts reset; nil without a
// limiter.
func (l *limiter) reply() rowHook {
	if l == nil {
		return nil
	}
	l.rows, l.bytes = 0, 0
	return l.hook
}

// row is the row p as the client gets it, or the stop of a cut reply. A
// row relay cut (p nil: longer than one packet) kills an agent's statement
// as a limit does.
func (l *limiter) row(p []byte, binary bool, types []byte) ([]byte, string) {
	if p == nil {
		if l.limits != nil {
			l.kill()
		}
		return nil, ""
	}
	out := l.masked(p, binary, types)
	switch {
	case out == nil || l.limits == nil:
		return out, ""
	case l.rows >= int64(l.limits.MaxRows):
		return nil, l.cut(strconv.Itoa(l.limits.MaxRows) + " rows")
	case l.bytes+int64(len(out)) > l.limits.MaxResultBytes:
		return nil, l.cut(strconv.FormatInt(l.limits.MaxResultBytes, 10) + " bytes")
	}
	l.rows++
	l.bytes += int64(len(out))
	return out, ""
}

// cut starts the kill and is the client's text of a reply cut at limit.
func (l *limiter) cut(limit string) string {
	l.kill()
	return "werbot: result truncated at " + limit
}

// masked is row p with its values masked; nil when p is malformed.
func (l *limiter) masked(p []byte, binary bool, types []byte) []byte {
	switch {
	case l.mask == nil:
		return p
	case !binary:
		return maskTextRow(p, l.mask)
	case types == nil: // a cursor's rows
		types = l.types
	}
	out, _ := maskBinaryRow(p, types, l.mask)
	return out
}

// notApproved refuses an approved write whose credential is not released.
const notApproved = "werbot: query denied: write not approved"

// agentWrite runs the approved text op of an agent, the client's COM_QUERY
// p (approve refuses every other command), as an approved write (Ruling G6): on a connection of its own as the
// resource's username with the credential the approval releases for
// exactly ApprovalText(op), in the session's database, with the client's
// collation and capabilities but MULTI_STATEMENTS (one statement). Its
// reply reaches the client through the session's limits and masking; e is
// its querylog line. The session's own connection never sees the write.
func (c *session) agentWrite(ctx context.Context, p []byte, op dbproxy.Op, v dbproxy.Verdict, e dbproxy.Entry, start time.Time) error {
	if c.h.WriteCredential == nil {
		return c.refuse(e, notApproved)
	}
	secret, err := c.h.WriteCredential(ctx, v.ApprovalID, sha256.Sum256([]byte(dbproxy.ApprovalText(op))))
	if err != nil {
		return c.refuse(e, notApproved)
	}
	l := c.acct
	l.User, l.DB, l.Secret, l.Caps = c.cfg.GetUsername(), op.DB, secret, l.Caps&^mysql.CLIENT_MULTI_STATEMENTS
	side, err := c.writeSide(ctx, l)
	if err != nil {
		slog.Warn("mysql: approved write: connection failed", "resource", c.s.Resource.Name,
			"error", secret.Redact(c.s.Secret.Redact(err.Error())))
		me := connectFailed(c.s, err)
		me.Message = secret.Redact(me.Message)
		return c.errReply(e, me.Code, me.State, me.Message)
	}
	defer side.quit()
	defer context.AfterFunc(ctx, side.close)()
	lim := newLimiter(c.h, func() { c.startKill(ctx, l, side.GetConnectionID()) })
	info, err := c.relayFrom(side, p, respResult, false, lim)
	info.ErrMsg = secret.Redact(info.ErrMsg)
	c.logReply(e, info, err, start)
	return err
}

// writeSide logs in for one approved write as l, within dialTimeout, and
// sets the agent's statement timeout (no READ ONLY) and autocommit.
func (c *session) writeSide(ctx context.Context, l dbLogin) (d *dbSide, err error) {
	defer recoverLogin(&err)
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	cl, err := dialDB(ctx, c.s.Dial, c.cfg, l)
	if err != nil {
		return nil, err
	}
	d = newDBSide(cl)
	stop := context.AfterFunc(ctx, d.close) // the setup has no deadline of its own
	err = d.query(timeoutSet(cl.GetServerVersion(), c.h.Limits.StatementTimeout)+", autocommit = 1", nil)
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

// quit ends a connection of the gateway's own: COM_QUIT, then close.
func (d *dbSide) quit() {
	_ = d.send([]byte{mysql.COM_QUIT})
	d.close()
}

// close closes the network connection; safe while another goroutine reads
// or writes it.
func (d *dbSide) close() { _ = d.Conn.Conn.Conn.Close() }
