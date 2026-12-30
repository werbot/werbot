package redisconnector

import (
	"cmp"
	"context"
	"crypto/sha256"
	"log/slog"
	"time"

	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// agentWrite runs the approved command args of an agent (op its operation)
// as an approved write (Rulings G2, O2): once every reply due before it is
// sent, on a connection of its own logged in as the resource's username
// with the credential the approval releases for exactly ApprovalText(op),
// in the session's database and protocol. Its reply takes its turn through
// the agent's limit and masking; e is its querylog line. The session's own
// connection never sees the write.
func (c *session) agentWrite(ctx context.Context, args [][]byte, op dbproxy.Op, v dbproxy.Verdict, e dbproxy.Entry) error {
	if c.h.WriteCredential == nil {
		return c.refuse(e, dbproxy.NotApproved)
	}
	secret, err := c.h.WriteCredential(ctx, v.ApprovalID, sha256.Sum256([]byte(dbproxy.ApprovalText(op))))
	if err != nil {
		return c.refuse(e, dbproxy.NotApproved)
	}
	if _, err := c.settle(); err != nil {
		return err
	}
	start := time.Now()
	side, err := dialDB(ctx, c.s.Dial, c.cfg, login{user: c.cfg.GetUsername(), secret: secret, db: op.DB, resp3: c.resp3.Load()})
	if err != nil {
		slog.Warn("redis: approved write: connection failed", "resource", c.s.Resource.Name,
			"error", secret.Redact(c.s.Secret.Redact(err.Error())))
		e.Error = dbproxy.ConnectionFailed(c.s.Resource.Name)
		c.g.Log(e)
		return c.reply(errorReply(e.Error))
	}
	defer side.close()
	defer context.AfterFunc(ctx, side.close)()
	if err := side.send(connredis.AppendCommand(nil, args)); err != nil {
		return err // it did not go out whole: no line
	}
	e.Bytes, e.Error, err = c.sideReply(side, secret)
	e.DurationUS = time.Since(start).Microseconds()
	c.g.Log(e)
	return err
}

// sideReply copies the reply of side to the client through
// a limit of its own with the session's bounds; errText is the database's
// error, without the credentials, or dbproxy.NoReply when the reply did not
// come whole.
func (c *session) sideReply(side *dbConn, secret gateway.Secret) (n int64, errText string, err error) {
	b, err := side.r.Peek(1)
	if err != nil {
		return 0, dbproxy.NoReply, err
	}
	if b[0] == '-' {
		errText = errorText(side.r, secret, c.s.Secret)
	}
	lim := limitOf(c.h)
	lim.resp3 = c.resp3.Load()
	c.q.wmu.Lock()
	defer c.q.wmu.Unlock()
	if _, n, err = copyReply(c.q.cw, side.r, lim); err != nil {
		return n, cmp.Or(errText, dbproxy.NoReply), err
	}
	return n, errText, c.q.cw.Flush()
}
