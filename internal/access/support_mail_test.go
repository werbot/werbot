package access_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/sdk"
)

// TestSupportNotARecipient: mail and channels tell the people of the customer about
// a request, a command, a plan and break-glass, and never support, which has the
// role admin, is named by the rule and is on call. Each has the text of what is asked.
func TestSupportNotARecipient(t *testing.T) {
	for name, c := range map[string]struct {
		template, kind string
		ask            func(t *testing.T, e supportEnv)
		want           func(e supportEnv) []uuid.UUID
	}{
		"access request": {"access_request", sdk.NotifyApproval, func(t *testing.T, e supportEnv) { e.access(t, e.f.MemberID) }, managers},
		"own request":    {"access_request", sdk.NotifyApproval, func(t *testing.T, e supportEnv) { e.access(t, e.support) }, managers},
		"command":        {"access_request", sdk.NotifyApproval, func(t *testing.T, e supportEnv) { e.command(t) }, managers},
		"plan":           {"access_request", sdk.NotifyApproval, func(t *testing.T, e supportEnv) { e.plan(t) }, managers},
		"break-glass": {"break_glass", sdk.NotifyBreakGlass, func(t *testing.T, e supportEnv) {
			setPolicy(t, e.pool, e.policy, "break_glass = true")
			_, err := e.svc.CreateRequest(bg, e.as(e.f.MemberID), access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "incident", BreakGlass: true})
			require.NoError(t, err)
		}, managers},
		"rule of a module": {"access_request", sdk.NotifyApproval, func(t *testing.T, e supportEnv) {
			e.rule.notify = []uuid.UUID{e.support, e.f.OtherMemberID}
			e.ruled(t)
			e.command(t)
		}, func(e supportEnv) []uuid.UUID { return []uuid.UUID{e.f.OtherMemberID} }},
		"added on call": {"access_request", sdk.NotifyApproval, func(t *testing.T, e supportEnv) {
			e.approvers(t, "users", e.f.AdminID)
			h, _ := hookOn(e.svc)
			h.set(func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
				return e.svc.Approvals().AddApprovers(ctx, tx, a.ID, []uuid.UUID{e.support, e.f.OtherMemberID}, sdk.ViaOnCall)
			})
			e.command(t)
		}, func(e supportEnv) []uuid.UUID { return []uuid.UUID{e.f.AdminID, e.f.OtherMemberID} }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			c.ask(t, e)
			var mails []string
			for _, u := range c.want(e) {
				mails = append(mails, emailOf(t, e.pool, u))
			}
			assert.ElementsMatch(t, mails, e.q.To(c.template))
			assert.Len(t, e.q.Sent(), len(mails), "no other mail")
			evs := e.ch.take()
			require.Len(t, evs, 1)
			assert.Equal(t, c.kind, evs[0].Kind)
			assert.ElementsMatch(t, c.want(e), evs[0].Recipients)
		})
	}
}

func managers(e supportEnv) []uuid.UUID { return []uuid.UUID{e.f.OwnerID, e.f.AdminID} }
