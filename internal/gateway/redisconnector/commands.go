package redisconnector

import (
	"bytes"
	"context"
	"strconv"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// handler serves one client command whose name it is registered under.
type handler func(c *session, ctx context.Context, args [][]byte) error

// handlers are the commands the gateway follows or answers itself; every
// other command is checked and sent as it is.
var handlers = map[string]handler{
	"AUTH": (*session).auth, "HELLO": (*session).hello, "SELECT": (*session).selectDB,
	"RESET": (*session).unsupported, "REPLCONF": (*session).unsupported, "SYNC": (*session).unsupported,
	"PSYNC": (*session).unsupported, "CLIENT": (*session).subcommand, "SCRIPT": (*session).subcommand,
	"MULTI": (*session).multiCmd, "EXEC": (*session).exec, "DISCARD": (*session).discard,
	"SUBSCRIBE": (*session).subscribe, "PSUBSCRIBE": (*session).subscribe, "SSUBSCRIBE": (*session).subscribe,
	"UNSUBSCRIBE": (*session).subscribe, "PUNSUBSCRIBE": (*session).subscribe, "SUNSUBSCRIBE": (*session).subscribe,
	"MONITOR": (*session).subscribe,
}

var (
	okReply   = []byte("+OK\r\n")
	execAbort = []byte("-EXECABORT Transaction discarded because of previous errors.\r\n")
	discardOp = [][]byte{[]byte("DISCARD")}
)

// command serves the client command args.
func (c *session) command(ctx context.Context, args [][]byte) error {
	var buf [16]byte
	if len(args[0]) <= len(buf) {
		if h := handlers[string(upper(buf[:0], args[0]))]; h != nil {
			return h(c, ctx, args)
		}
	}
	_, err := c.run(ctx, args, slot{})
	return err
}

// run checks args and sends them in sl unless refused; sent reports that
// they went to the session's database.
func (c *session) run(ctx context.Context, args [][]byte, sl slot) (sent bool, err error) {
	sl.start = time.Now()
	op := opOf(args, c.dbNum)
	v, err := c.g.Check(ctx, op)
	if err != nil {
		return false, err
	}
	if !v.Allow && len(v.Obligations) > 0 {
		v = c.approve(ctx, args, op, v)
	}
	sl.e = c.entry(args, v, sl.start)
	switch {
	case !v.Allow:
		return false, c.refuse(sl.e, dbproxy.DeniedText(v))
	case v.ApprovalID != "" && c.h.Limits != nil:
		return false, c.agentWrite(ctx, args, op, v, sl.e)
	}
	return true, c.send(args, sl)
}

// forward sends a transaction's EXEC or DISCARD unchecked: it carries no
// operation of its own, and the transaction must end.
func (c *session) forward(args [][]byte, sl slot) error {
	sl.start = time.Now()
	sl.e = c.entry(args, dbproxy.Verdict{}, sl.start)
	c.multi, c.aborted = false, false
	if sl.swap != nil {
		sl.e.Decision, sl.e.Error = "deny", string(bytes.TrimSpace(execAbort[1:]))
		return c.send(discardOp, sl)
	}
	return c.send(args, sl)
}

// refuse answers the client's command with the gateway's error msg and logs
// e as denied; inside MULTI the transaction is aborted.
func (c *session) refuse(e dbproxy.Entry, msg string) error {
	e.Decision, e.Error = "deny", msg
	c.g.Log(e)
	c.aborted = c.aborted || c.multi
	return c.reply(errorReply(msg))
}

// notHere refuses a command whose effect the session cannot follow where
// it is: inside MULTI, or once frames pass through.
func (c *session) notHere(args [][]byte) error {
	where := "inside MULTI"
	if c.pass {
		where = "after SUBSCRIBE or MONITOR"
	}
	e := c.entry(args, dbproxy.Verdict{}, time.Now())
	return c.refuse(e, "werbot: "+string(upper(nil, args[0]))+" "+where+" is not supported")
}

// auth answers AUTH itself: the session is logged in already, and a
// client's credential never reaches the database.
func (c *session) auth(_ context.Context, args [][]byte) error {
	if c.multi || c.pass {
		return c.notHere(args)
	}
	c.g.Log(c.entry(args, dbproxy.Verdict{}, time.Now()))
	return c.reply(okReply)
}

// hello sends HELLO without its AUTH options (Ruling G5) as a barrier and
// follows the protocol it sets.
func (c *session) hello(ctx context.Context, args [][]byte) error {
	if c.multi || c.pass {
		return c.notHere(args)
	}
	fwd, ok := stripAuth(args)
	if !ok {
		return c.refuse(c.entry(args, dbproxy.Verdict{}, time.Now()), "werbot: HELLO AUTH needs a username and a password")
	}
	head, err := c.barrier(ctx, fwd)
	if resp3, ok := protocol(head, fwd); ok {
		c.resp3.Store(resp3)
	}
	return err
}

// protocol is the protocol a HELLO of args set once the database answered
// it with head; ok is false when it set none.
func protocol(head []byte, args [][]byte) (resp3, ok bool) {
	if len(head) == 0 || (head[0] != '%' && head[0] != '*') || len(args) < 2 {
		return false, false
	}
	switch string(args[1]) {
	case "2":
		return false, true
	case "3":
		return true, true
	}
	return false, false
}

// selectDB sends SELECT as a barrier: the next command is judged in the
// database it selected.
func (c *session) selectDB(ctx context.Context, args [][]byte) error {
	if c.multi || c.pass {
		return c.notHere(args)
	}
	head, err := c.barrier(ctx, args)
	if len(head) > 0 && head[0] == '+' && len(args) == 2 {
		if n, perr := strconv.Atoi(string(args[1])); perr == nil {
			c.dbNum = strconv.Itoa(n)
		}
	}
	return err
}

// barrier runs args and, once sent, waits for their reply; head is its
// first bytes, nil when args were not sent.
func (c *session) barrier(ctx context.Context, args [][]byte) ([]byte, error) {
	sent, err := c.run(ctx, args, slot{barrier: true})
	if !sent || err != nil {
		return nil, err
	}
	return c.settle()
}

// unsupported refuses a command after which the database's replies no
// longer answer one command each: RESET (the session's state), REPLCONF
// (no reply to a client that is no replica), SYNC and PSYNC (a
// replication stream).
func (c *session) unsupported(_ context.Context, args [][]byte) error {
	return c.refuse(c.entry(args, dbproxy.Verdict{}, time.Now()), "werbot: "+string(upper(nil, args[0]))+" is not supported")
}

// unsupportedSubs are the subcommands that do the same: CLIENT REPLY
// (OFF and SKIP silence replies) and SCRIPT DEBUG (the Lua debugger
// answers EVAL with many replies).
var unsupportedSubs = map[string]string{"CLIENT": "REPLY", "SCRIPT": "DEBUG"}

// subcommand refuses an unsupported subcommand; the others are checked as usual.
func (c *session) subcommand(ctx context.Context, args [][]byte) error {
	name := string(upper(nil, args[0]))
	if sub := unsupportedSubs[name]; len(args) > 1 && bytes.EqualFold(args[1], []byte(sub)) {
		return c.refuse(c.entry(args, dbproxy.Verdict{}, time.Now()), "werbot: "+name+" "+sub+" is not supported")
	}
	_, err := c.run(ctx, args, slot{})
	return err
}

func (c *session) multiCmd(ctx context.Context, args [][]byte) error {
	sent, err := c.run(ctx, args, slot{})
	if sent && !c.multi && !c.pass {
		c.multi, c.aborted = true, false
	}
	return err
}

// exec ends a transaction: one the gateway refused a command of is
// discarded and answered with EXECABORT.
func (c *session) exec(ctx context.Context, args [][]byte) error {
	switch {
	case !c.multi:
		_, err := c.run(ctx, args, slot{})
		return err
	case c.aborted:
		return c.forward(args, slot{swap: execAbort})
	}
	return c.forward(args, slot{})
}

func (c *session) discard(ctx context.Context, args [][]byte) error {
	if !c.multi {
		_, err := c.run(ctx, args, slot{})
		return err
	}
	return c.forward(args, slot{})
}

// subscribe sends a command after which the database's frames pass
// through: their number per command is the database's to tell.
func (c *session) subscribe(ctx context.Context, args [][]byte) error {
	if c.multi {
		return c.notHere(args)
	}
	// in RESP3 a subscribe's confirmations are push frames: no reply answers it
	mark := c.resp3.Load() && !bytes.EqualFold(args[0], []byte("MONITOR"))
	_, err := c.run(ctx, args, slot{pass: true, mark: mark})
	return err
}

// upper appends b in upper case to dst.
func upper(dst, b []byte) []byte {
	for _, ch := range b {
		if 'a' <= ch && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		dst = append(dst, ch)
	}
	return dst
}
