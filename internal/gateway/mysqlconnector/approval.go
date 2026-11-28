package mysqlconnector

import (
	"context"
	"slices"
	"strconv"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// onlyApproval are the obligations retry mode lifts.
var onlyApproval = []string{gateway.ObligationApproval}

// approve decides op, which the Guard denied with obligations v, in retry
// mode (Ruling C5): a MySQL client cannot wait for an approval, so it gets
// the ticket and runs op again once approved. A prepare is allowed: the
// approval of its statement is asked at each execute, with its parameters.
// No approval covers an execute with long data (its value is not shown) or
// an agent's operation that cannot run as an approved write: one that is
// not the text of a COM_QUERY (a prepared statement, the USE of
// COM_INIT_DB or the login, the SHOW COLUMNS of COM_FIELD_LIST), one of
// more statements than one (the write runs without MULTI_STATEMENTS), or
// one inside the agent's transaction (Ruling T7-b).
func (c *session) approve(ctx context.Context, op dbproxy.Op, v dbproxy.Verdict) dbproxy.Verdict {
	switch {
	case op.Kind == "parse" && slices.Equal(v.Obligations, onlyApproval):
		v.Allow, v.Obligations, v.Message = true, nil, ""
		return v
	case op.Kind == "execute" && c.hasLongData(op.Statement):
		return dbproxy.Refused(v, "approval with long data is not supported")
	}
	if why := c.agentRefusal(op); why != "" {
		return dbproxy.Refused(v, why)
	}
	return c.g.RetryApproval(ctx, op, v)
}

// agentRefusal is why op of an agent cannot run as an approved write; ""
// when it can, or for a person.
func (c *session) agentRefusal(op dbproxy.Op) string {
	switch {
	case c.h.Limits == nil:
		return ""
	case op.Kind != "query" || c.cmd != mysql.COM_QUERY:
		return "approved writes require a text query"
	case c.g.Classify(op.Text).Statements != 1:
		return "approved writes run one statement at a time"
	case c.status&mysql.SERVER_STATUS_IN_TRANS != 0:
		return "approved writes run outside a transaction"
	}
	return ""
}

// hasLongData reports whether the statement the Guard names name holds
// parameters sent as long data since its last execute.
func (c *session) hasLongData(name string) bool {
	id, err := strconv.ParseUint(name, 10, 32)
	if err != nil {
		return false
	}
	st := c.live(uint32(id))
	return st != nil && slices.Contains(st.long, true)
}
