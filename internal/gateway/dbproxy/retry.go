package dbproxy

import (
	"context"

	"github.com/werbot/werbot/internal/gateway"
)

// unavailable denies an op whose approval could not be requested.
const unavailable = "approval unavailable, try again later"

// RetryMessage tells a client that cannot wait for an approval (retry mode)
// where to approve the operation and to run it again once approved.
func RetryMessage(id, url string) string {
	return "werbot: approval required " + id + ": " + url + "; rerun after approval"
}

// RetryApproval asks for the approval v obliges op to without waiting, for
// a protocol whose client cannot wait for it: a Verdict without the sole
// obligation "approval" is returned as it is. An op no approval may cover, a
// session without an Approver or a failed request denies. An approval granted
// before decides op again with it, as Approve does: a rule that came meanwhile
// may still deny (the Verdict then carries no ApprovalID). Otherwise the
// Verdict denies with RetryMessage and carries the ticket: the client reruns
// op once approved and the rerun reuses the approval.
func (g *Guard) RetryApproval(ctx context.Context, op Op, v Verdict) Verdict {
	if v.Allow || len(v.Obligations) != 1 || v.Obligations[0] != gateway.ObligationApproval {
		return v
	}
	text, st, deny := g.approvalOf(op, v)
	if deny != "" {
		return Refused(v, deny)
	}
	if g.h.Approver == nil {
		return Refused(v, unavailable)
	}
	t, err := g.h.Approver.RequestApproval(ctx, text, v.Classes, v.PolicyIDs)
	if err != nil {
		return Refused(v, unavailable)
	}
	if t.Status == "approved" {
		if v = g.approved(op, st, text, v); v.Allow {
			v.ApprovalID, v.ApprovalURL = t.ID, t.URL
		}
		return v
	}
	v.ApprovalID, v.ApprovalURL = t.ID, t.URL
	return Refused(v, RetryMessage(t.ID, t.URL))
}
