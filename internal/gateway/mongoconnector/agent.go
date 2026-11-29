package mongoconnector

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// notApproved refuses an approved write whose credential is not released.
const notApproved = "werbot: query denied: write not approved"

// transactionFields mark a command of a transaction (or a retryable
// write's): an approved write runs alone on a connection of its own.
var transactionFields = []string{"txnNumber", "autocommit", "startTransaction"}

// approve decides op, which the Guard denied with obligations v, in retry
// mode (Ruling C4): a MongoDB client cannot wait for an approval, so it gets
// the ticket and runs the command again once approved. No approval covers
// an opaque text (its display is not the command), nor an agent's command
// that cannot run as an approved write (Ruling G2): one of a transaction
// or one without a reply (moreToCome).
func (c *session) approve(ctx context.Context, op dbproxy.Op, m mongodb.Message, v dbproxy.Verdict, textErr error) dbproxy.Verdict {
	switch {
	case errors.Is(textErr, mongodb.ErrTextTooLarge):
		return dbproxy.Refused(v, "query too long to approve (16384 bytes)")
	case op.Opaque:
		return dbproxy.Refused(v, "not allowed ("+strings.Join(v.Classes, ", ")+")")
	case c.h.Limits != nil && inTransaction(m):
		return dbproxy.Refused(v, "approved writes run outside a transaction")
	}
	return c.g.RetryApproval(ctx, op, v)
}

// inTransaction reports a command that names a transaction or expects no reply.
func inTransaction(m mongodb.Message) bool {
	if m.Flags&mongodb.MoreToCome != 0 {
		return true
	}
	for _, k := range transactionFields {
		if _, err := m.Body.LookupErr(k); err == nil {
			return true
		}
	}
	return false
}

// agentWrite runs the approved command m of an agent as an approved write
// (Ruling G2, O2): on a connection of its own, logged in as the resource's
// username with the credential the approval releases for exactly
// ApprovalText(op). Its replies reach the client with their responseTo,
// within the agent's limits and masking; e is its querylog line. The
// agent's own connection never sees the write.
func (c *session) agentWrite(ctx context.Context, m mongodb.Message, op dbproxy.Op, v dbproxy.Verdict, e dbproxy.Entry, start time.Time) error {
	if c.h.WriteCredential == nil {
		return c.refuse(m, e, notApproved)
	}
	secret, err := c.h.WriteCredential(ctx, v.ApprovalID, sha256.Sum256([]byte(dbproxy.ApprovalText(op))))
	if err != nil {
		return c.refuse(m, e, notApproved)
	}
	side, err := c.dial(ctx, false, secret)
	if err != nil {
		slog.Warn("mongodb: approved write: connection failed", "resource", c.s.Resource.Name,
			"error", secret.Redact(c.s.Secret.Redact(err.Error())))
		e.Error = "werbot: connection to " + c.s.Resource.Name + " failed"
		c.g.Log(e)
		return c.replyTo(m, hostUnreachable(c.s.Resource.Name))
	}
	defer side.close()
	defer context.AfterFunc(ctx, side.close)()
	return c.forward(side, m, e, start)
}
