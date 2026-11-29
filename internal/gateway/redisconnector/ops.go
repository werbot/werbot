package redisconnector

import (
	"bytes"
	"context"
	"strings"
	"time"

	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// maxValue bounds a value in a command's querylog line; the name and the
// first argument are cut to dbproxy.MaxLogText.
const maxValue = 256

// tooLong refuses the approval of a text no approver can read whole.
const tooLong = "query too long to approve (16384 bytes)"

// outsideTx refuses an agent's approved write the session cannot run alone.
const outsideTx = "approved writes run outside a transaction"

// opOf is the operation of args in database db: their redis-cli text with
// secret values masked. Args over sqlclass.MaxText bytes in all give a cut
// text of the name and first argument that is opaque (Ruling G7).
func opOf(args [][]byte, db string) dbproxy.Op {
	size := 0
	for _, a := range args {
		size += len(a)
	}
	if size > sqlclass.MaxText {
		return dbproxy.Op{Kind: "query", Text: connredis.FormatArgs(connredis.MaskArgs(args[:min(2, len(args))])) + " " + dbproxy.Truncated,
			DB: db, Opaque: true}
	}
	return dbproxy.Op{Kind: "query", Text: connredis.FormatArgs(connredis.MaskArgs(args)), DB: db}
}

// approve asks in retry mode for the approval the Guard obliges op, the
// command args, to. No approval covers a cut text, nor an agent's write
// the session cannot run on a connection of its own: inside MULTI, once
// frames pass through, or a command that changes the state of the
// connection it runs on (Ruling T7-c).
func (c *session) approve(ctx context.Context, args [][]byte, op dbproxy.Op, v dbproxy.Verdict) dbproxy.Verdict {
	switch {
	case op.Opaque:
		return dbproxy.Refused(v, tooLong)
	case c.h.Limits != nil && (c.multi || c.pass):
		return dbproxy.Refused(v, outsideTx)
	case c.h.Limits != nil && len(args[0]) <= maxStateName && sessionState[string(upper(nil, args[0]))]:
		return dbproxy.Refused(v, stateChange)
	}
	return c.g.RetryApproval(ctx, op, v)
}

// stateChange refuses an agent's approval of a command that changes the
// session's connection.
const stateChange = "approved writes cannot change the session state"

// sessionState are the commands whose effect stays with the connection
// they run on; maxStateName is the longest name.
var sessionState = map[string]bool{"SELECT": true, "HELLO": true, "MULTI": true, "EXEC": true, "DISCARD": true,
	"WATCH": true, "UNWATCH": true, "SUBSCRIBE": true, "PSUBSCRIBE": true, "SSUBSCRIBE": true, "UNSUBSCRIBE": true,
	"PUNSUBSCRIBE": true, "SUNSUBSCRIBE": true, "MONITOR": true, "CLIENT": true, "READONLY": true, "READWRITE": true,
	"ASKING": true, "QUIT": true}

const maxStateName = len("PUNSUBSCRIBE")

// deniedText is the client's text of an operation the Guard denied; a
// pending approval's retry message goes as it is.
func deniedText(v dbproxy.Verdict) string {
	if v.ApprovalID != "" {
		return v.Message
	}
	return "werbot: query denied: " + v.Message
}

// entry is the querylog line of the command args as v decided it, started at start.
func (c *session) entry(args [][]byte, v dbproxy.Verdict, start time.Time) dbproxy.Entry {
	return dbproxy.Entry{T: start.Sub(c.t0), Kind: "command", Text: journalText(args, c.cfg.GetRecordValues()), DB: c.dbNum,
		Classes: v.Classes, Tables: v.Tables, Decision: "allow", PolicyIDs: v.PolicyIDs}
}

// journalText is the querylog text of args, masked: the name and the first
// argument, and with values the later arguments too, each cut to maxValue
// bytes; a cut argument ends in "…".
func journalText(args [][]byte, values bool) string {
	args = connredis.MaskArgs(args)
	n := min(2, len(args))
	if values {
		n = len(args)
	}
	var b strings.Builder
	for i, a := range args[:n] {
		if i > 0 {
			b.WriteByte(' ')
		}
		limit := maxValue
		if i < 2 {
			limit = dbproxy.MaxLogText
		}
		b.WriteString(cutArg(a, limit))
	}
	return dbproxy.LogText(b.String())
}

// cutArg is a in redis-cli form, cut to limit bytes with "…" at its end
// (inside the quotes of a quoted one, so the text still splits).
func cutArg(a []byte, limit int) string {
	if len(a) <= limit {
		return connredis.FormatArgs([][]byte{a})
	}
	s := connredis.FormatArgs([][]byte{a[:limit]})
	if strings.HasSuffix(s, `"`) {
		return s[:len(s)-1] + `…"`
	}
	return s + "…"
}

// stripAuth is HELLO args without every AUTH option (Rulings G5, T7-b):
// each AUTH token after the name, in any case and position (in the place
// of the protocol version, after SETNAME, as SETNAME's value), goes with
// the two arguments after it, so no part of a client credential reaches
// the database. ok is false for an AUTH without two arguments after it.
func stripAuth(args [][]byte) (out [][]byte, ok bool) {
	out = append(make([][]byte, 0, len(args)), args[0])
	for i := 1; i < len(args); i++ {
		if !bytes.EqualFold(args[i], []byte("AUTH")) {
			out = append(out, args[i])
			continue
		}
		if i+2 >= len(args) {
			return nil, false
		}
		i += 2
	}
	return out, true
}
