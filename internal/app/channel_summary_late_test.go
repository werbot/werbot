package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

// lateClient is the River client of a server, set when the server runs.
type lateClient struct{ *river.Client[pgx.Tx] }

func (l *lateClient) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return l.Client.InsertTx(ctx, tx, args, opts)
}

// deadMail is a mail server that does not answer for the 10 s that the mailer waits.
type deadMail struct {
	river.WorkerDefaults[notify.SendEmailArgs]
}

func (deadMail) Work(ctx context.Context, _ *river.Job[notify.SendEmailArgs]) error {
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
	}
	return context.DeadlineExceeded
}

// summaryRig is a channelRig with the channel slack that gathers in River jobs, beside a dead
// mail server.
type summaryRig struct {
	channelRig
	slack  *chatChannel
	client *lateClient
}

func newSummaryRig(t *testing.T) summaryRig {
	t.Helper()
	pool, _ := dbtest.New(t)
	r := summaryRig{channelRig{s: &services{}, pool: pool, sys: dbtest.SystemPool(t, pool), f: dbtest.Seed(t, pool), mails: &dbtest.Mails{}},
		&chatChannel{kind: "slack"}, &lateClient{}}
	r.s.Access = access.New(pool, r.mails, fixedSettings{}, access.Config{WebURL: "https://werbot.test", Channels: accessChannels{r.s}, Jobs: r.client})
	r.f.ApprovalPolicy(t, pool, "prod", access.ModeManual, `{"resource_ids": ["`+r.f.ResourceID.String()+`"]}`, `{"all_users": true}`, `{}`)
	workers := river.NewWorkers()
	access.RegisterApprovalJobs(workers, r.s.Access)
	river.AddWorker(workers, &deadMail{})
	r.s.modules, r.client.Client = channelServer(t, pool, r.s.Access, workers, r.slack.module())
	dbtest.Unchanged(t, r.sys, dbtest.NewFullTenant(t, r.sys, "b").ID)
	return r
}

// asked is a request of the member about which slack has got its message.
func (r summaryRig) asked(t *testing.T) access.Approval {
	t.Helper()
	a := r.request(t, "x")
	require.Eventually(t, func() bool { return len(r.slack.of(sdk.NotifyApproval)) == 1 }, 20*time.Second, 20*time.Millisecond)
	return a
}

// summarize leaves the requests of the requester of a to a summary for the owner, due now.
func (r summaryRig) summarize(t *testing.T, a access.Approval) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return r.s.Access.Approvals().Summarize(t.Context(), tx, a.ID, r.f.OwnerID, "slack")
	}))
	_, err := r.sys.Exec(t.Context(), "UPDATE river_job SET scheduled_at = now(), state = 'available' WHERE kind = 'approval.mail_summary' AND state = 'scheduled'")
	require.NoError(t, err)
}

// summaries is how many summaries slack has got.
func (r summaryRig) summaries() int { return len(r.slack.of(sdk.NotifyRequestsWaiting)) }

// cancelled waits until n summaries have ended without a message.
func (r summaryRig) cancelled(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var got int
		err := r.sys.QueryRow(t.Context(), `SELECT count(*) FROM river_job
			WHERE kind = 'notify.channel' AND args->'n'->>'Kind' = $1 AND state = 'cancelled'`, sdk.NotifyRequestsWaiting).Scan(&got)
		return err == nil && got == n
	}, 30*time.Second, 20*time.Millisecond, "summaries that end without a message: %d", n)
}

// TestChannelSummaryRetry: the channel refuses a summary, and the approver decides all before
// it is tried again. Nothing waits any more, so nothing goes.
func TestChannelSummaryRetry(t *testing.T) {
	r := newSummaryRig(t)
	a := r.asked(t)
	r.slack.refuses(1)
	r.summarize(t, a)
	require.Eventually(t, func() bool { return r.slack.refusals() == 0 }, 20*time.Second, time.Millisecond)
	_, err := r.s.Access.Decide(t.Context(), r.f.Principal(r.f.OwnerID), a.ID, true, "")
	require.NoError(t, err)
	r.cancelled(t, 1)
	assert.Zero(t, r.summaries())
}

// TestChannelSummaryBesideDeadMail: a mail server that does not answer does not hold up the
// summary of a chat.
func TestChannelSummaryBesideDeadMail(t *testing.T) {
	for name, mails := range map[string]int{"no mails": 0, "20 mails": 20} {
		t.Run(name, func(t *testing.T) {
			r := newSummaryRig(t)
			a := r.asked(t)
			for range mails {
				_, err := r.client.Insert(t.Context(), notify.SendEmailArgs{To: "a@example.test", Template: "access_request"}, nil)
				require.NoError(t, err)
			}
			r.summarize(t, a)
			require.Eventually(t, func() bool { return r.summaries() == 1 }, 20*time.Second, 20*time.Millisecond)
			var tried, queued int
			require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE attempt > 0), count(*) FROM river_job WHERE kind = $1",
				notify.SendEmailArgs{}.Kind()).Scan(&tried, &queued))
			assert.Equal(t, mails, queued)
			assert.LessOrEqual(t, tried, mails/2, "control: the mails still wait for the server")
		})
	}
}

// TestChannelSummarySuspended: nobody can decide in an organization that is not active, so its
// channel gets no summary, and gets one again when the organization is active.
func TestChannelSummarySuspended(t *testing.T) {
	r := newSummaryRig(t)
	a := r.asked(t)
	state := func(s string) {
		_, err := r.sys.Exec(t.Context(), "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1", r.f.OrgID, s)
		require.NoError(t, err)
	}
	r.summarize(t, a)
	require.Eventually(t, func() bool { return r.summaries() == 1 }, 20*time.Second, 20*time.Millisecond, "active")
	for i, s := range []string{orgstate.Suspended, orgstate.PendingDeletion} {
		state(s)
		r.summarize(t, a)
		r.cancelled(t, i+1)
		assert.Equal(t, 1, r.summaries(), s)
	}
	state(orgstate.Active)
	r.summarize(t, a)
	require.Eventually(t, func() bool { return r.summaries() == 2 }, 20*time.Second, 20*time.Millisecond, "active again")
}

// TestBlockedChannelsWait: a chat gets nothing about the requests of a blocked organization,
// which still expire. What was to be said waits until it is active again.
func TestBlockedChannelsWait(t *testing.T) {
	r := newSummaryRig(t)
	a := r.asked(t)
	set := func(sql string, args ...any) {
		t.Helper()
		_, err := r.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	held := func() (n int) {
		require.NoError(t, r.sys.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind = 'notify.channel' AND state = 'scheduled'
			AND scheduled_at > now() AND attempted_at IS NOT NULL`).Scan(&n))
		return n
	}
	set("UPDATE organization SET state = 'blocked' WHERE id = $1", r.f.OrgID)
	set("UPDATE approval SET expires_at = now() - interval '1 minute' WHERE id = $1", a.ID)
	n, err := r.s.Access.Expire(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Eventually(t, func() bool { return held() == 2 }, 20*time.Second, 20*time.Millisecond, "the change and the denial")
	assert.Len(t, r.slack.of(sdk.NotifyApproval), 1, "from before the block")
	assert.Empty(t, r.slack.of(sdk.NotifyDenial))

	set("UPDATE organization SET state = 'active' WHERE id = $1", r.f.OrgID)
	set("UPDATE river_job SET scheduled_at = now(), state = 'available' WHERE kind = 'notify.channel' AND state = 'scheduled'")
	require.Eventually(t, func() bool { return len(r.slack.of(sdk.NotifyDenial)) == 1 && len(r.slack.of(sdk.NotifyApproval)) == 2 }, 20*time.Second, 20*time.Millisecond)
}
