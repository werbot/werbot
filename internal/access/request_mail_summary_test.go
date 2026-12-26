package access_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
)

// inTime waits for the jobs of the requests and checks that each approver has one summary to
// come, before a expires.
func (e *mailEnv) inTime(t *testing.T, a access.Approval) {
	t.Helper()
	e.done(t, "approval.mail")
	var n int
	var last time.Time
	require.NoError(t, e.pool.QueryRow(bg, "SELECT count(*), max(scheduled_at) FROM river_job WHERE kind = 'approval.mail_summary' AND state = 'scheduled'").Scan(&n, &last))
	assert.Equal(t, 2, n, "one for each approver")
	assert.True(t, last.Before(a.ExpiresAt), "the summary at %v, the request ends at %v", last, a.ExpiresAt)
}

// TestRequestMailSummaryInTime: a command past MailsAtOnce is in a summary before it expires,
// also one that is asked for right after a summary has gone. A summary counts neither
// decided nor withdrawn nor expired requests, and an empty one does not go.
func TestRequestMailSummaryInTime(t *testing.T) {
	e := newMailEnv(t)
	e.starts(t, e.jobs)
	person, owner := e.f.Principal(e.f.MemberID), e.f.Principal(e.f.OwnerID)
	ask := func() access.Approval {
		in := commandInput(e.f)
		in.Command = "rm " + uuid.NewString()
		return requestCommand(t, e.svc, in)
	}
	deny := func(a access.Approval) {
		_, err := e.svc.Decide(bg, owner, a.ID, false, "")
		require.NoError(t, err)
	}
	expire := func(a access.Approval) {
		_, err := e.pool.Exec(bg, "UPDATE approval SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1", a.ID)
		require.NoError(t, err)
	}
	counts := func() (out []string) {
		for _, m := range e.q.Of(summaryMail) {
			if m.To == emailOf(t, e.pool, e.f.OwnerID) {
				out = append(out, m.Data["count"])
			}
		}
		assert.Equal(t, e.deciders(t, len(out)), e.got(summaryMail))
		return out
	}

	var made []access.Approval
	for range access.MailsAtOnce + 1 {
		made = append(made, ask())
	}
	sixth := made[access.MailsAtOnce]
	assert.Less(t, 2*access.SummaryEvery, sixth.ExpiresAt.Sub(sixth.CreatedAt), "the summary after the next one is in time too")
	e.inTime(t, sixth)
	e.summariesDue(t)
	require.Equal(t, []string{"6"}, counts())

	next := ask()
	e.inTime(t, next)
	deny(made[0])
	expire(made[1])
	require.NoError(t, e.svc.Cancel(bg, person, e.asks(t, person, 1)[0].ID))
	e.done(t, "approval.mail")
	e.summariesDue(t)
	require.Equal(t, []string{"6", "5"}, counts())

	for _, a := range append(made[2:], next) {
		deny(a)
	}
	require.NoError(t, e.svc.Cancel(bg, person, e.asks(t, person, 1)[0].ID))
	expire(ask())
	e.done(t, "approval.mail")
	assert.Equal(t, 2, e.waits(t, "approval.mail_summary"))
	e.summariesDue(t)
	assert.Equal(t, []string{"6", "5"}, counts(), "nothing is open")
	assert.Equal(t, e.deciders(t, access.MailsAtOnce), e.got(requestMail))
}

// TestRequestMailSummaryRuns: a request does not rely on a summary that already runs, which
// may have counted before it.
func TestRequestMailSummaryRuns(t *testing.T) {
	e := newMailEnv(t)
	e.starts(t, e.jobs)
	person := e.f.Principal(e.f.MemberID)
	e.asks(t, person, access.MailsAtOnce+1)
	e.done(t, "approval.mail")
	_, err := e.pool.Exec(bg, "UPDATE river_job SET state = 'running' WHERE kind = 'approval.mail_summary'")
	require.NoError(t, err)
	e.inTime(t, e.asks(t, person, 1)[0])
}
