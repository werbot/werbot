package access_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// newGatherEnv is a mailEnv with the channels slack and teams.
func newGatherEnv(t *testing.T) *mailEnv {
	t.Helper()
	e := newMailEnv(t)
	e.svc = access.New(e.app, e.q, e.set, access.Config{WebURL: "https://werbot.test", Jobs: e, Channels: e.ch})
	e.svc.AddChannelKind("slack")
	e.svc.AddChannelKind("teams")
	e.jobs = e.server(t)
	return e
}

// summarize is Summarize in a transaction of org.
func (e *mailEnv) summarize(org uuid.UUID, a access.Approval, approver uuid.UUID, channel string) error {
	return dbx.InOrg(bg, e.app, org, uuid.Nil, func(tx pgx.Tx) error {
		return e.svc.Approvals().Summarize(bg, tx, a.ID, approver, channel)
	})
}

// summary is an event of a summary and what the channel says for it when it sends.
type summary struct {
	access.ChannelEvent
	View access.ChannelView
}

// summaries are the events since the last take with what the channel says for each.
func (e *mailEnv) summaries(t *testing.T) (out []summary) {
	t.Helper()
	for _, ev := range e.ch.take() {
		approver := uuid.Nil
		if len(ev.Recipients) > 0 {
			approver = ev.Recipients[0]
		}
		v, err := e.svc.WaitingView(bg, ev.OrgID, ev.RequesterID, approver)
		require.NoError(t, err)
		out = append(out, summary{ev, v})
	}
	return out
}

// waiting is the summary of n open requests of requester in org for to (nobody: the shared
// chat of channel).
func (e *mailEnv) waiting(t *testing.T, org, requester uuid.UUID, channel, text string, to ...uuid.UUID) summary {
	t.Helper()
	who := loginOf(t, e.pool, requester)
	return summary{access.ChannelEvent{Kind: sdk.NotifyRequestsWaiting, OrgID: org, Recipients: to, Channel: channel, RequesterID: requester},
		access.ChannelView{Title: "Requests of " + who,
			Text: "Requests of " + who + text + " No break-glass access is among them: each has a message of its own.",
			URL:  "https://werbot.test/activity/requests?tab=to_approve"}}
}

// TestChannelSummary: what a channel leaves to the summary is one message for each channel
// and approver, and one for its shared chat, also with two servers and for the requests of
// an agent. It has the number of the requests that wait then: not the decided, withdrawn and
// expired ones, nor break-glass, which waits for nobody.
func TestChannelSummary(t *testing.T) {
	e := newGatherEnv(t)
	e.starts(t, e.jobs, e.server(t))
	person, owner := e.f.Principal(e.f.MemberID), e.f.Principal(e.f.OwnerID)
	made := append(e.asks(t, person, access.MailsAtOnce-1), e.asks(t, e.run(t, e.f.MemberID), 1)...)
	e.asks(t, e.f.Principal(e.f.OtherMemberID), 1)
	_, err := e.ask(person, true)
	require.NoError(t, err)
	e.ch.take()
	for _, a := range made {
		for _, to := range []uuid.UUID{e.f.OwnerID, e.f.AdminID, e.f.OtherMemberID, uuid.Nil} {
			require.NoError(t, e.summarize(e.f.OrgID, a, to, "slack"))
		}
		require.NoError(t, e.summarize(e.f.OrgID, a, e.f.OwnerID, "teams"))
	}
	e.done(t, "approval.mail")
	require.Equal(t, 5, e.waits(t, "approval.mail_summary"), "one for each target of a channel")
	assert.Empty(t, e.ch.take())

	_, err = e.svc.Decide(bg, owner, made[0].ID, false, "")
	require.NoError(t, err)
	require.NoError(t, e.svc.Cancel(bg, person, made[1].ID))
	_, err = e.pool.Exec(bg, "UPDATE approval SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1", made[2].ID)
	require.NoError(t, err)
	e.ch.take()
	e.summariesDue(t)
	assert.ElementsMatch(t, []summary{
		e.waiting(t, e.f.OrgID, e.f.MemberID, "slack", " that wait for you: 2. Decide them in Werbot.", e.f.OwnerID),
		e.waiting(t, e.f.OrgID, e.f.MemberID, "slack", " that wait for you: 2. Decide them in Werbot.", e.f.AdminID),
		e.waiting(t, e.f.OrgID, e.f.MemberID, "slack", " that wait for a decision: 2. Decide them in Werbot."),
		e.waiting(t, e.f.OrgID, e.f.MemberID, "teams", " that wait for you: 2. Decide them in Werbot.", e.f.OwnerID),
	}, e.summaries(t), "who cannot decide them gets nothing")
	_, err = e.svc.WaitingView(bg, e.f.OrgID, e.f.MemberID, e.f.OtherMemberID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Empty(t, e.q.Of(summaryMail), "the mails have a count of their own")
}

// TestChannelSummaryNoneOpen: when nothing waits any more, nothing goes, to the approver or
// to the shared chat, also when the channel was told before the last decision.
func TestChannelSummaryNoneOpen(t *testing.T) {
	e := newGatherEnv(t)
	e.starts(t, e.jobs)
	made := e.asks(t, e.f.Principal(e.f.MemberID), 2)
	for _, a := range made {
		require.NoError(t, e.summarize(e.f.OrgID, a, e.f.OwnerID, "slack"))
		require.NoError(t, e.summarize(e.f.OrgID, a, uuid.Nil, "slack"))
	}
	e.done(t, "approval.mail")
	require.Equal(t, 2, e.waits(t, "approval.mail_summary"))
	said := func(n int) {
		for _, to := range []uuid.UUID{e.f.OwnerID, uuid.Nil} {
			v, err := e.svc.WaitingView(bg, e.f.OrgID, e.f.MemberID, to)
			if n == 0 {
				require.ErrorIs(t, err, apperr.ErrNotFound)
				continue
			}
			require.NoError(t, err)
			assert.Contains(t, v.Text, fmt.Sprintf(": %d. ", n))
		}
	}
	for i, a := range made {
		said(len(made) - i)
		_, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), a.ID, true, "")
		require.NoError(t, err)
	}
	said(0)
	e.ch.take()
	e.summariesDue(t)
	assert.Empty(t, e.ch.take())
}

// TestChannelSummaryOfTwoOrganizations: the same requester and approver have a summary in each
// organization, with the requests of that one only. A transaction of one organization
// summarizes nothing of the other, and a channel that nobody registered has no summary.
func TestChannelSummaryOfTwoOrganizations(t *testing.T) {
	e := newGatherEnv(t)
	b := dbtest.Seed(t, e.pool)
	b.ApprovalPolicy(t, e.pool, "prod", access.ModeManual, onResource(b.ResourceID), allUsers, noOne)
	_, err := e.pool.Exec(bg, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member'), ($1, $3, 'admin')", b.OrgID, e.f.MemberID, e.f.OwnerID)
	require.NoError(t, err)
	e.starts(t, e.jobs)
	ofA := e.asks(t, e.f.Principal(e.f.MemberID), 3)[0]
	ofB, err := e.svc.CreateRequest(bg, b.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &b.ResourceID, Reason: "x"})
	require.NoError(t, err)
	e.done(t, "approval.mail")
	e.ch.take()

	require.ErrorIs(t, e.summarize(b.OrgID, ofA, e.f.OwnerID, "slack"), sdk.ErrNotFound)
	require.ErrorIs(t, e.summarize(e.f.OrgID, ofA, e.f.OwnerID, "irc"), sdk.ErrInvalidArgument)
	assert.Zero(t, e.waits(t, "approval.mail_summary"))

	require.NoError(t, e.summarize(e.f.OrgID, ofA, e.f.OwnerID, "slack"))
	var foreign int
	require.NoError(t, e.pool.QueryRow(bg, "SELECT count(*) FROM river_job WHERE kind = 'approval.mail_summary' AND args->>'org_id' <> $1", e.f.OrgID).Scan(&foreign))
	assert.Zero(t, foreign)
	require.NoError(t, e.summarize(b.OrgID, ofB, e.f.OwnerID, "slack"))
	e.summariesDue(t)
	assert.ElementsMatch(t, []summary{
		e.waiting(t, e.f.OrgID, e.f.MemberID, "slack", " that wait for you: 3. Decide them in Werbot.", e.f.OwnerID),
		e.waiting(t, b.OrgID, e.f.MemberID, "slack", " that wait for you: 1. Decide them in Werbot.", e.f.OwnerID),
	}, e.summaries(t))
}
