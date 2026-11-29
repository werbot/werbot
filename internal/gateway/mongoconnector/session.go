package mongoconnector

import (
	"context"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// maxJournal is the longest command text of a querylog line; a longer one
// is cut and ends with "…".
const maxJournal = 4096

// loop reads the client's messages one at a time, each validated whole,
// and answers each before it reads the next. It ends when the client
// leaves (nil), or with the error that ended the session: a message that
// breaks the frame rules is logged as denied and closes the session.
func (c *session) loop(ctx context.Context) error {
	for {
		m, err := mongodb.ReadMessage(c.cr)
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case errors.Is(err, mongodb.ErrRejected):
			c.g.Log(dbproxy.Entry{T: time.Since(c.t0), Kind: "command", Decision: "deny", Error: err.Error()})
			return err
		case err != nil:
			return err
		}
		if err := c.serve(ctx, m); err != nil {
			return err
		}
	}
}

// serve answers the handshake and client logins itself and checks every
// other command.
func (c *session) serve(ctx context.Context, m mongodb.Message) error {
	name := firstKey(m)
	switch {
	case m.OpCode == mongodb.OpQuery:
		c.wbuf = mongodb.AppendOpReply(c.wbuf[:0], c.nextID(), m.RequestID, c.hello(name))
		return c.write(c.wbuf)
	case name == "hello" || name == "isMaster" || name == "ismaster":
		return c.replyTo(m, c.hello(name))
	case name == "saslStart" || name == "saslContinue" || name == "authenticate":
		return c.replyTo(m, saslRefused)
	}
	return c.command(ctx, m, name)
}

// hello is the gateway's hello reply to the client's command name.
func (c *session) hello(name string) []byte {
	return localHello(c.up.hello, name != "hello", c.connID, time.Now())
}

// firstKey is the command name of m: the first key of its body.
func firstKey(m mongodb.Message) string {
	e, err := m.Body.IndexErr(0)
	if err != nil {
		return ""
	}
	return e.Key()
}

// command checks the command m and, once allowed, runs it: on the
// session's connection, or an approved agent write on a connection of its
// own.
func (c *session) command(ctx context.Context, m mongodb.Message, name string) error {
	start := time.Now()
	op, textErr := operation(m, name)
	v, refusal := c.decide(ctx, op, m, name, textErr)
	e := c.entry(op, v, start)
	switch {
	case refusal != "":
		return c.refuse(m, e, refusal)
	case v.ApprovalID != "" && c.h.Limits != nil:
		return c.agentWrite(ctx, m, op, v, e, start)
	}
	return c.forward(c.up, m, e, start)
}

// operation is the Op of command m: its CommandText in its $db. A text the
// gateway cannot build is opaque, shown as the command name.
func operation(m mongodb.Message, name string) (dbproxy.Op, error) {
	op := dbproxy.Op{Kind: "query", DB: stringOf(m.Body, "$db")}
	text, err := mongodb.CommandText(m)
	if err != nil {
		op.Text, op.Opaque = "{"+strconv.Quote(name)+": "+dbproxy.Truncated+"}", true
		return op, err
	}
	op.Text = text
	return op, nil
}

// decide is the verdict on op and, when refused, the client's text:
// allowed_databases first, then the Guard, an approval in retry mode.
func (c *session) decide(ctx context.Context, op dbproxy.Op, m mongodb.Message, name string, textErr error) (dbproxy.Verdict, string) {
	if refusal := c.databases(op, name); refusal != "" {
		return dbproxy.Verdict{}, refusal
	}
	v, _ := c.g.Check(ctx, op) // Check never fails
	if !v.Allow && len(v.Obligations) > 0 {
		v = c.approve(ctx, op, m, v, textErr)
	}
	if !v.Allow {
		return v, deniedText(v)
	}
	return v, ""
}

// deniedText is the client's text of an operation the Guard denied; a
// pending approval's retry message goes as it is (Ruling C4).
func deniedText(v dbproxy.Verdict) string {
	if v.ApprovalID != "" {
		return v.Message
	}
	return "werbot: query denied: " + v.Message
}

// entry is the querylog line of op as v decided it, started at start: the
// text cut to maxJournal, the whole text kept for the classes of the fast path.
func (c *session) entry(op dbproxy.Op, v dbproxy.Verdict, start time.Time) dbproxy.Entry {
	e := dbproxy.Entry{T: start.Sub(c.t0), Kind: "command", Text: op.Text, DB: op.DB,
		Classes: v.Classes, Tables: v.Tables, Decision: "allow", PolicyIDs: v.PolicyIDs}
	if len(op.Text) > maxJournal {
		e.Text = gateway.TruncateUTF8(op.Text, maxJournal) + "…"
		if len(op.Text) <= sqlclass.MaxText {
			e.Full = op.Text
		}
	}
	return e
}

// refuse answers m with Unauthorized msg (no reply under moreToCome) and
// logs e as denied; the session goes on.
func (c *session) refuse(m mongodb.Message, e dbproxy.Entry, msg string) error {
	e.Decision, e.Error = "deny", msg
	c.g.Log(e)
	return c.replyTo(m, unauthorized(msg))
}

// forward sends m to the database of up and copies its replies to the
// client; e is logged with the first reply (an exhaust stream's later
// replies follow it), or at once under moreToCome.
func (c *session) forward(up *upstream, m mongodb.Message, e dbproxy.Entry, start time.Time) error {
	if _, err := up.conn.Write(m.Raw); err != nil {
		return err
	}
	if m.Flags&mongodb.MoreToCome != 0 {
		e.DurationUS = time.Since(start).Microseconds()
		c.g.Log(e)
		return nil
	}
	lim, id := c.budget(), m.RequestID
	for first := true; ; first = false {
		r, err := c.frame(up, id, lim)
		id = r.id // an exhaust stream's next frame answers this one (mongod's makeExhaustMessage)
		if first {
			e.Bytes, e.DurationUS = r.n, time.Since(start).Microseconds()
			if r.cut {
				e.Error = lim.message()
			}
			c.g.Log(e)
		}
		switch {
		case err != nil:
			return err
		case r.cut && r.more: // the database goes on with a stream the client no longer reads
			return errors.New("mongodb: " + lim.message())
		case !r.more:
			return nil
		}
	}
}
