package access_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const (
	requestMail = "access_request"
	summaryMail = "access_requests_waiting"
)

// mailEnv is a supportEnv whose service gathers the mails of requests in River jobs. The
// owner and the admin decide.
type mailEnv struct {
	supportEnv
	jobs *river.Client[pgx.Tx] // set by server, read when a request is made
}

func newMailEnv(t *testing.T) *mailEnv {
	t.Helper()
	if left := time.Until(time.Now().Truncate(access.SummaryEvery).Add(access.SummaryEvery)); left < 20*time.Second {
		time.Sleep(left) // no summary becomes due during the test
	}
	e := &mailEnv{supportEnv: newSupportEnv(t)}
	setPolicy(t, e.pool, e.policy, "break_glass = true, requesters = '"+everybody+"'")
	dbtest.OneRateWindow(t, e.pool)
	e.svc = access.New(e.app, e.q, e.set, access.Config{WebURL: "https://werbot.test", Jobs: e})
	e.jobs = e.server(t)
	return e
}

func (e *mailEnv) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	return e.jobs.InsertTx(ctx, tx, args, opts)
}

// server is another server on the database, which works no job before it is started.
func (e *mailEnv) server(t *testing.T) *river.Client[pgx.Tx] {
	t.Helper()
	workers := river.NewWorkers()
	access.RegisterApprovalJobs(workers, e.svc)
	client, err := jobs.NewClient(e.app, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return client
}

// starts starts servers until the end of the test.
func (e *mailEnv) starts(t *testing.T, servers ...*river.Client[pgx.Tx]) {
	t.Helper()
	for _, s := range servers {
		require.NoError(t, s.Start(bg))
		t.Cleanup(func() { _ = s.Stop(bg) })
	}
}

// waits counts the jobs of kind that have not been completed.
func (e *mailEnv) waits(t *testing.T, kind string) (n int) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT count(*) FROM river_job WHERE kind = $1 AND state <> 'completed'", kind).Scan(&n))
	return n
}

// done waits until no job of kind is left.
func (e *mailEnv) done(t *testing.T, kind string) {
	t.Helper()
	require.Eventually(t, func() bool { return e.waits(t, kind) == 0 }, 20*time.Second, 10*time.Millisecond, kind)
}

// summariesDue makes the summaries due and waits until they are done.
func (e *mailEnv) summariesDue(t *testing.T) {
	t.Helper()
	_, err := e.pool.Exec(bg, "UPDATE river_job SET scheduled_at = now(), state = 'available' WHERE kind = 'approval.mail_summary' AND state = 'scheduled'")
	require.NoError(t, err)
	e.done(t, "approval.mail_summary")
}

// asks makes n access requests as p.
func (e *mailEnv) asks(t *testing.T, p principal.Principal, n int) (out []access.Approval) {
	t.Helper()
	for range n {
		a, err := e.ask(p, false)
		require.NoError(t, err)
		require.Equal(t, access.StatusPending, a.Status)
		out = append(out, a)
	}
	return out
}

// got counts the emails of template that each address has got.
func (e *mailEnv) got(template string) map[string]int {
	out := map[string]int{}
	for _, to := range e.q.To(template) {
		out[to]++
	}
	return out
}

// deciders is n for the owner and the admin.
func (e *mailEnv) deciders(t *testing.T, n int) map[string]int {
	t.Helper()
	return map[string]int{emailOf(t, e.pool, e.f.OwnerID): n, emailOf(t, e.pool, e.f.AdminID): n}
}

// TestRequestMailsGathered: the first MailsAtOnce requests of a person, by hand and by an
// agent, mail each approver at once. The others are one mail at the end of SummaryEvery with
// the number of requests that still wait for the approver then. Another person has a count of
// its own, and break-glass always mails at once and does not count.
func TestRequestMailsGathered(t *testing.T) {
	e := newMailEnv(t)
	e.starts(t, e.jobs)
	person := e.f.Principal(e.f.MemberID)
	for range 2 {
		_, err := e.ask(person, true)
		require.NoError(t, err)
	}
	assert.Equal(t, e.deciders(t, 2), e.got("break_glass"))

	made := e.asks(t, person, access.MailsAtOnce-1)
	made = append(made, e.asks(t, e.run(t, e.f.MemberID), 1)...)
	e.done(t, "approval.mail")
	assert.Equal(t, e.deciders(t, access.MailsAtOnce), e.got(requestMail))
	assert.Zero(t, e.waits(t, "approval.mail_summary"), "nothing is left for a summary")

	made = append(made, e.asks(t, person, 3)...)
	made = append(made, e.asks(t, e.run2(t), 1)...)
	command := requestCommand(t, e.svc, commandInput(e.f))
	e.done(t, "approval.mail")
	assert.Equal(t, e.deciders(t, access.MailsAtOnce), e.got(requestMail))
	assert.Equal(t, 2, e.waits(t, "approval.mail_summary"), "one for each approver")
	e.asks(t, e.f.Principal(e.f.OtherMemberID), 1)
	e.done(t, "approval.mail")
	assert.Equal(t, e.deciders(t, access.MailsAtOnce+1), e.got(requestMail), "another person")

	_, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), made[0].ID, true, "")
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), command.ID, false, "")
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, "UPDATE approval SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1", made[1].ID)
	require.NoError(t, err)
	e.summariesDue(t)
	assert.Equal(t, e.deciders(t, 1), e.got(summaryMail))
	for _, m := range e.q.Of(summaryMail) {
		assert.Equal(t, map[string]string{"requester": loginOf(t, e.pool, e.f.MemberID), "count": "7", "url": "https://werbot.test/activity/requests?tab=to_approve"}, m.Data)
	}
	assert.Equal(t, e.deciders(t, access.MailsAtOnce+1), e.got(requestMail))
}

// run2 is a run of a second agent of the member.
func (e *mailEnv) run2(t *testing.T) principal.Principal {
	t.Helper()
	return runPrincipal(t, e.pool, e.f, e.f.MemberID, "second")
}

// TestRequestMailsOfTwoOrganizations: a person in two organizations has a count and a summary
// in each of them, also with an approver who decides in both.
func TestRequestMailsOfTwoOrganizations(t *testing.T) {
	e := newMailEnv(t)
	b := dbtest.Seed(t, e.pool)
	b.ApprovalPolicy(t, e.pool, "prod", access.ModeManual, onResource(b.ResourceID), allUsers, noOne)
	_, err := e.pool.Exec(bg, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member'), ($1, $3, 'admin')", b.OrgID, e.f.MemberID, e.f.OwnerID)
	require.NoError(t, err)
	e.starts(t, e.jobs)
	e.asks(t, e.f.Principal(e.f.MemberID), access.MailsAtOnce+2)
	for range access.MailsAtOnce + 1 {
		_, err := e.svc.CreateRequest(bg, b.Principal(e.f.MemberID), access.CreateRequestInput{ResourceID: &b.ResourceID, Reason: "x"})
		require.NoError(t, err)
	}
	e.done(t, "approval.mail")
	both, onlyA := emailOf(t, e.pool, e.f.OwnerID), emailOf(t, e.pool, e.f.AdminID)
	ownerB, adminB := emailOf(t, e.pool, b.OwnerID), emailOf(t, e.pool, b.AdminID)
	assert.Equal(t, map[string]int{both: 2 * access.MailsAtOnce, onlyA: access.MailsAtOnce, ownerB: access.MailsAtOnce, adminB: access.MailsAtOnce}, e.got(requestMail))
	e.summariesDue(t)
	counts := map[string][]string{}
	for _, m := range e.q.Of(summaryMail) {
		counts[m.To] = append(counts[m.To], m.Data["count"])
	}
	slices.Sort(counts[both])
	assert.Equal(t, map[string][]string{both: {"6", "7"}, onlyA: {"7"}, ownerB: {"6"}, adminB: {"6"}}, counts)
}

// TestRequestMailSummaryNoneOpen: when nothing waits for the approver any more, there is no
// summary. The job that queues the summaries is completed in the transaction that queues
// them, so a server that dies does not queue anything twice.
func TestRequestMailSummaryNoneOpen(t *testing.T) {
	e := newMailEnv(t)
	e.starts(t, e.jobs)
	made := e.asks(t, e.f.Principal(e.f.MemberID), access.MailsAtOnce+1)
	e.done(t, "approval.mail")
	require.Equal(t, 2, e.waits(t, "approval.mail_summary"))
	var together int // two jobs at once can each queue the summary of one approver
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM river_job WHERE kind = 'approval.mail_summary'
		AND xmin IN (SELECT xmin FROM river_job WHERE kind = 'approval.mail' AND state = 'completed')`).Scan(&together))
	assert.Equal(t, 2, together)
	for _, a := range made {
		_, err := e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), a.ID, true, "")
		require.NoError(t, err)
	}
	e.summariesDue(t)
	assert.Empty(t, e.q.Of(summaryMail))
}

// TestRequestMailServers: what is to be mailed waits in the database: a server that has
// stopped leaves it to another one, and two of them send each mail once.
func TestRequestMailServers(t *testing.T) {
	e := newMailEnv(t)
	e.asks(t, e.f.Principal(e.f.MemberID), access.MailsAtOnce+2) // no server works yet
	assert.Empty(t, e.q.Sent())
	first := e.server(t)
	require.NoError(t, first.Start(bg))
	e.done(t, "approval.mail")
	require.NoError(t, first.Stop(bg))
	require.Equal(t, 2, e.waits(t, "approval.mail_summary"))

	e.starts(t, e.server(t), e.server(t))
	e.asks(t, e.f.Principal(e.f.MemberID), 6)
	e.done(t, "approval.mail")
	e.summariesDue(t)
	assert.Equal(t, e.deciders(t, access.MailsAtOnce), e.got(requestMail))
	assert.Equal(t, e.deciders(t, 1), e.got(summaryMail))
}

// brokenOnce is an email queue whose first call fails.
type brokenOnce struct {
	*dbtest.Mails
	failed bool
}

func (q *brokenOnce) EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	if !q.failed {
		q.failed = true
		return errors.New("queue down")
	}
	return q.Mails.EnqueueTx(ctx, tx, to, template, data)
}

// TestRequestMailRetried: a job that fails is tried again and nobody misses a mail.
func TestRequestMailRetried(t *testing.T) {
	e := newMailEnv(t)
	e.svc = access.New(e.app, &brokenOnce{Mails: e.q}, e.set, access.Config{WebURL: "https://werbot.test", Jobs: e})
	e.starts(t, e.server(t))
	e.asks(t, e.f.Principal(e.f.MemberID), 1)
	e.done(t, "approval.mail")
	assert.Equal(t, e.deciders(t, 1), e.got(requestMail))
}

// TestRequestMailOfFormerApprover: who can no longer decide when the job runs is not told
// what was asked for.
func TestRequestMailOfFormerApprover(t *testing.T) {
	e := newMailEnv(t)
	e.asks(t, e.f.Principal(e.f.MemberID), 1)
	requestCommand(t, e.svc, commandInput(e.f))
	_, err := e.pool.Exec(bg, "UPDATE membership SET role = 'member' WHERE org_id = $1 AND user_id = $2", e.f.OrgID, e.f.AdminID)
	require.NoError(t, err)
	e.starts(t, e.jobs)
	e.done(t, "approval.mail")
	assert.Equal(t, map[string]int{emailOf(t, e.pool, e.f.OwnerID): 2}, e.got(requestMail))
}

// TestRequestMailOfNoRequest: a request that was not stored mails nobody, nor does one that
// was decided or has gone to another step before its job ran, and who has left is not mailed.
func TestRequestMailOfNoRequest(t *testing.T) {
	e := newMailEnv(t)
	hook, _ := hookOn(e.svc)
	hook.set(func(context.Context, pgx.Tx, sdk.Approval) error { return errors.New("no") })
	_, err := e.ask(e.f.Principal(e.f.MemberID), false)
	require.Error(t, err)
	assert.Zero(t, e.waits(t, "approval.mail"))
	hook.set(nil)

	made := e.asks(t, e.f.Principal(e.f.MemberID), 3)
	_, err = e.pool.Exec(bg, "UPDATE approval SET step = 1 WHERE id = $1", made[2].ID)
	require.NoError(t, err)
	_, err = e.svc.Decide(bg, e.f.Principal(e.f.OwnerID), made[0].ID, true, "")
	require.NoError(t, err)
	disable(t, e.pool, e.f.OrgID, e.f.AdminID)
	e.q.Reset()
	e.starts(t, e.jobs)
	e.done(t, "approval.mail")
	mails := e.q.Of(requestMail)
	require.Len(t, mails, 1)
	assert.Equal(t, emailOf(t, e.pool, e.f.OwnerID), mails[0].To)
	assert.Equal(t, "https://werbot.test/activity/requests?id="+made[1].ID.String(), mails[0].Data["url"])
	assert.Equal(t, "1h", mails[0].Data["duration"])
}
