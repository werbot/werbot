package pgconnector

import (
	"github.com/jackc/pgx/v5/pgproto3"
)

// copyDeniedText is the error of a COPY in a session without bulk copy
// (gateway.Restrictions.NoBulkCopy): a moderator could not see its data.
const copyDeniedText = gatewayPrefix + " COPY is not allowed in this session"

var (
	// copyDenied is the ErrorResponse the client gets in place of a COPY's reply.
	copyDenied, _ = (&pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "42501", Message: copyDeniedText}).Encode(nil)
	// copyFail follows each query and execute to the database: a COPY FROM
	// STDIN reads it as its data and fails; anywhere else the database
	// ignores it.
	copyFail, _ = (&pgproto3.CopyFail{Message: copyDeniedText}).Encode(nil)
)

// guardCopy keeps COPY off the session of c and d: a COPY FROM STDIN fails
// on the copyFail after its query, before any client data (which the
// database then ignores); a COPY TO STDOUT is canceled (cancel) and its data
// dropped. The client gets copyDenied in place of the operation's reply.
func guardCopy(c *clientSide, d *dbSide, cancel func()) {
	c.copyFail = copyFail
	d.copy = &copyGuard{cancel: cancel}
}

// copyGuard takes the database's replies of a COPY: it sends none of
// them to the client.
type copyGuard struct {
	cancel  func() // cancels the running query of the session
	copying bool   // between a copy response and the end of its operation
}

// takes reports whether the guard handles a reply of type typ: a copy
// response (CopyInResponse, CopyOutResponse, CopyBothResponse) or a reply
// within a COPY. Without NoBulkCopy the guard is nil and relay never asks.
func (g *copyGuard) takes(typ byte) bool {
	return g.copying || typ == 'G' || typ == 'H' || typ == 'W'
}

// reply handles a reply of n body bytes the guard takes: a copy response
// starts a COPY (an outgoing one is canceled), its data is dropped, its
// CommandComplete or ErrorResponse ends it as copyDenied with a "deny"
// querylog line; a notice and the like pass.
func (g *copyGuard) reply(d *dbSide, typ byte, n int) error {
	switch typ {
	case 'G', 'H', 'W':
		g.copying = true
		if it := d.head(); it != nil {
			it.entry.Decision = "deny"
			it.err = "42501: " + copyDeniedText // whatever ends the COPY
		}
		if typ != 'G' { // a COPY FROM STDIN ends on copyFail
			g.cancel()
		}
	case 'd', 'c':
	case 'C', 'E':
		g.copying = false
		if _, err := d.r.Discard(n); err != nil {
			return err
		}
		if _, err := d.w.Write(copyDenied); err != nil {
			return err
		}
		d.reply('E', copyDenied[5:])
		return nil
	default:
		return d.forward(typ, n)
	}
	_, err := d.r.Discard(n)
	return err
}
