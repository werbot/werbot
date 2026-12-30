package dbproxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/werbot/werbot/internal/gateway"
)

// maxApprovalText is the longest text an approval can carry
// (RequestApprovalRequest.command).
const maxApprovalText = 16384

// ApprovalText is what the approvers of op read and what its approval
// covers (op_sha256 is its SHA-256): a line with the database (quoted when
// it holds a control character), the text, and for an execute with
// parameters a line with them as the querylog shows them. An approval in one
// database, or of one set of parameters, never covers another. A tool call's
// is the tool and its canonical arguments (Params[0]): "<tool> <json>"; a
// file op's is its text with the resolved paths. An op with Approval has that.
func ApprovalText(op Op) string {
	if op.Approval != "" {
		return op.Approval
	}
	switch op.Kind {
	case "tool_call":
		return toolApprovalText(op)
	case "file":
		return op.Text
	}
	db := op.DB
	if strings.ContainsFunc(db, unicode.IsControl) {
		db = strconv.Quote(db)
	}
	text := "-- database: " + db + "\n" + op.Text
	if len(op.Params) == 0 {
		return text
	}
	params, _ := json.Marshal(LogParams(op.Params)) // a []string always marshals
	return text + "\n-- params: " + string(params)
}

// toolApprovalText is "<tool> <canonical arguments>" of a tool call; the
// tool alone without arguments.
func toolApprovalText(op Op) string {
	if len(op.Params) == 0 {
		return op.Text
	}
	return op.Text + " " + op.Params[0]
}

// Approve asks for the approval v obliges op to and waits for it: notify
// tells the client the ticket before a wait (an approval granted before is
// not waited for). Once approved, op is decided again with the approval: a
// rule that came meanwhile may still deny. A denied or expired approval, a
// request past the limit, or a text the approvers cannot be shown whole, denies with its message; a gateway
// that drains or a client that leaves is the error. An approved statement
// covers its executes with the same parameters for approvalReuse.
func (g *Guard) Approve(ctx context.Context, op Op, v Verdict, notify func(id, url string, timeout time.Duration) error) (Verdict, error) {
	text, st, deny := g.approvalOf(op, v)
	if deny != "" {
		return Refused(v, deny), nil
	}
	err := g.h.Approve(ctx, gateway.ApprovalInput{Command: text, Classes: v.Classes, Reasons: v.PolicyIDs},
		func(id, url string, timeout time.Duration) error {
			v.ApprovalID, v.ApprovalURL = id, url
			if timeout == 0 {
				return nil
			}
			return notify(id, url, timeout)
		})
	switch {
	case errors.Is(err, gateway.ErrApprovalDenied):
		return Refused(v, "approval denied"), nil
	case errors.Is(err, gateway.ErrApprovalTimeout):
		return Refused(v, "approval timed out"), nil
	case errors.Is(err, gateway.ErrTooManyApprovals):
		return Refused(v, err.Error()), nil
	case err != nil:
		return v, err
	}
	return g.approved(op, st, text, v), nil
}

// approvalOf is the text the approvers of op read and the statement the
// approval covers; deny is the message of an op no approval may cover: a text
// the approvers cannot be shown whole, or a statement Check did not see.
func (g *Guard) approvalOf(op Op, v Verdict) (text string, st *statement, deny string) {
	text = ApprovalText(op)
	if len(text) > maxApprovalText || cutParams(op.Params) {
		return "", nil, TooLongToApprove
	}
	st, ok := g.approvable(op)
	if !ok {
		return "", nil, denyMessage("", v.Classes)
	}
	return text, st, ""
}

// cutParams reports parameters LogParams cut: their display is not the whole
// value, so no approval may cover them.
func cutParams(ps []string) bool { return len(ps) > 0 && ps[len(ps)-1] == Truncated }

// approvable is the statement of a parse or execute op, which must be the
// parsed text; a query has none. An execute without a text (the connector
// cannot tell which statement runs) is never approvable.
func (g *Guard) approvable(op Op) (*statement, bool) {
	if op.Kind != "parse" && op.Kind != "execute" {
		return nil, true
	}
	g.checkMu.Lock()
	defer g.checkMu.Unlock()
	st := g.stmts[op.Statement]
	return st, st != nil && st.sha == g.sha(op) && (op.Text != "" || op.Kind == "parse")
}

// approved decides op again with its approval granted and, once allowed,
// remembers the approved text of its statement.
func (g *Guard) approved(op Op, st *statement, text string, v Verdict) Verdict {
	d := g.h.PDP.Decide(g.request(op, v.Classes, v.Tables, v.WriteTables, true))
	if !d.Allow {
		g.denied(op.Text, v.Classes, d.Reasons)
		v.PolicyIDs = d.Reasons
		return Refused(v, denyMessage(d.Message, v.Classes))
	}
	if st != nil {
		g.checkMu.Lock()
		defer g.checkMu.Unlock()
		st.approved, st.approvedAt = sha256.Sum256([]byte(text)), time.Now()
	}
	v.Allow, v.Obligations, v.Message, v.PolicyIDs = true, nil, "", d.Reasons
	return v
}

// Refused is v denied with message.
func Refused(v Verdict, message string) Verdict {
	v.Allow, v.Obligations, v.Message = false, nil, message
	return v
}
