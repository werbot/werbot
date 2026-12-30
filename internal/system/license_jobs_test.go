package system_test

import (
	"context"
	"crypto/ed25519"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/system"
)

// jobEnv is licEnv with Licenses that mail through emails at the clock now.
type jobEnv struct {
	licEnv
	jobs   *system.Licenses
	emails *dbtest.Mails
	clock  *time.Time
}

func newJobEnv(t *testing.T) jobEnv {
	t.Helper()
	e := jobEnv{licEnv: newLicEnv(t), emails: &dbtest.Mails{}, clock: new(time.Time)}
	*e.clock = e.now
	e.jobs = system.NewLicenses(system.LicenseConfig{Pool: e.pool, Emails: e.emails, WebURL: "https://w.example",
		Keys: map[string]ed25519.PublicKey{"test": e.priv.Public().(ed25519.PublicKey)},
		Now:  func() time.Time { return *e.clock }, Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, e.jobs.Load(context.Background()))
	e.setAdmin(t, e.f.OwnerID, false) // who is one decides who gets the mails
	return e
}

// mails returns the mails queued since the last call.
func (e jobEnv) mails() []dbtest.Mail {
	defer e.emails.Reset()
	return e.emails.Sent()
}

// store uploads a license edited by edit as the owner, an instance admin meanwhile.
func (e jobEnv) store(t *testing.T, edit func(*license.Payload)) {
	t.Helper()
	was := e.count(t, "SELECT count(*) FROM users WHERE id = $1 AND instance_admin", e.f.OwnerID) == 1
	e.setAdmin(t, e.f.OwnerID, true)
	defer e.setAdmin(t, e.f.OwnerID, was)
	_, err := e.jobs.Set(e.as(e.f.OwnerID), e.f.Principal(e.f.OwnerID), e.token(t, edit))
	require.NoError(t, err)
}

func (e jobEnv) email(t *testing.T, id uuid.UUID) (email string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT email FROM users WHERE id = $1", id).Scan(&email))
	return email
}

func (e jobEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func (e jobEnv) state(t *testing.T) (state string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT state FROM license").Scan(&state))
	return state
}

func TestLicenseCheckTransitions(t *testing.T) {
	e := newJobEnv(t)
	ctx := context.Background()
	org2 := dbtest.Org(t, e.pool)
	owner2 := dbtest.User(t, e.pool, org2, "owner")
	exp := e.now.AddDate(0, 0, 40)
	e.store(t, func(p *license.Payload) { p.ExpiresAt = exp })
	require.Equal(t, "valid", e.state(t))
	next := e.listen(t)
	owners := []string{e.email(t, e.f.OwnerID), e.email(t, owner2)}
	data := func(status string) map[string]string {
		return map[string]string{"status": status, "expires_at": exp.UTC().Format("2006-01-02"),
			"grace_ends_at": exp.Add(license.Grace).UTC().Format("2006-01-02"), "url": "https://w.example/settings/license"}
	}
	expectMails := func(status, msg string) {
		t.Helper()
		var want []dbtest.Mail
		for _, to := range owners {
			want = append(want, dbtest.Mail{To: to, Template: "license_expiring", Data: data(status)})
		}
		assert.ElementsMatch(t, want, e.mails(), msg)
	}
	events := func() int {
		return e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'license.state'")
	}

	require.NoError(t, e.jobs.Check(ctx))
	assert.Zero(t, events(), "valid stays valid")
	assert.Empty(t, e.mails(), "no mail while valid")

	*e.clock = exp.Add(-20 * 24 * time.Hour)
	e.exec(t, "UPDATE license SET notified_at = $1", e.clock.Add(-time.Hour)) // a change mails despite a recent mail
	require.NoError(t, e.jobs.Check(ctx))
	assert.Equal(t, "warning", e.state(t))
	assert.Equal(t, "", next(), "replicas reload the license")
	assert.Equal(t, 2, e.count(t, `SELECT count(DISTINCT org_id) FROM audit_event WHERE action = 'license.state'
		AND actor_kind = 'system' AND actor_user_id IS NULL AND target_id = 'lic-1'
		AND data = '{"from": "valid", "to": "warning", "license_id": "lic-1"}'`), "one event in every organization")
	expectMails("warning", "every owner of the installation")

	require.NoError(t, e.jobs.Check(ctx))
	assert.Equal(t, 2, events(), "a repeat records nothing")
	assert.Empty(t, e.mails(), "a repeat mails nothing")

	*e.clock = e.clock.Add(license.Grace) // inside warning, 6 days before the end
	e.exec(t, "UPDATE license SET notified_at = $1", e.clock.Add(-system.MailEvery+time.Second))
	require.NoError(t, e.jobs.Check(ctx))
	assert.Empty(t, e.mails(), "less than a week since the last mail")
	e.exec(t, "UPDATE license SET notified_at = $1", e.clock.Add(-system.MailEvery))
	require.NoError(t, e.jobs.Check(ctx))
	expectMails("warning", "a week after the last mail")
	assert.Equal(t, 2, events(), "a reminder is no state change")

	for _, step := range []struct {
		at     time.Time
		status string
	}{{exp.Add(24 * time.Hour), "grace"}, {exp.Add(15 * 24 * time.Hour), "expired"}} {
		*e.clock = step.at
		e.exec(t, "UPDATE license SET notified_at = $1", step.at.Add(-24*time.Hour)) // a change mails despite a recent mail
		before := events()
		require.NoError(t, e.jobs.Check(ctx))
		assert.Equal(t, step.status, e.state(t))
		assert.Equal(t, before+2, events(), step.status)
		expectMails(step.status, step.status)
	}

	*e.clock = e.clock.Add(system.MailEvery)
	require.NoError(t, e.jobs.Check(ctx))
	assert.Empty(t, e.mails(), "no reminders once expired")
	assert.Equal(t, 6, events())
}

func TestLicenseCheckWithoutLicense(t *testing.T) {
	e := newJobEnv(t)
	require.NoError(t, e.jobs.Check(context.Background()), "no license")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'license.state'"))
	assert.Empty(t, e.mails())

	exp := e.now.AddDate(0, 0, 40)
	e.store(t, func(p *license.Payload) { p.ExpiresAt = exp })
	e.exec(t, "UPDATE license SET payload = payload || ' '")
	*e.clock = exp.Add(24 * time.Hour)
	require.NoError(t, e.jobs.Check(context.Background()), "a row that does not verify")
	assert.Equal(t, "valid", e.state(t), "a row that does not verify keeps its state")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'license.state'"))
	assert.Empty(t, e.mails())
}

func TestLicenseUsage(t *testing.T) {
	e := newJobEnv(t)
	ctx := context.Background()
	org2 := dbtest.Org(t, e.pool)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", org2, e.f.OwnerID)
	only2 := dbtest.User(t, e.pool, org2, "member")
	active := func(org uuid.UUID, kind string, subject uuid.UUID, days int) {
		e.exec(t, "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, $2, $3, $4)",
			org, e.now.AddDate(0, 0, -days), kind, subject)
	}
	active(e.f.OrgID, "human", e.f.OwnerID, 1)
	active(org2, "human", e.f.OwnerID, 2) // the same person in another organization
	active(org2, "human", only2, 3)
	active(e.f.OrgID, "human", e.f.AdminID, 29)
	active(e.f.OrgID, "human", e.f.MemberID, 30) // the window is today and the 29 days before
	a1, a2, a3 := uuid.New(), uuid.New(), uuid.New()
	active(e.f.OrgID, "agent", a1, 2)
	active(e.f.OrgID, "agent", a1, 3)
	active(e.f.OrgID, "agent", a2, 40)
	active(e.f.OrgID, "agent", a3, 5)

	const setUp = "SELECT count(*) FROM installation WHERE setup_at IS NOT NULL"
	require.Zero(t, e.count(t, setUp), "control: accounts by SQL")
	require.NoError(t, e.jobs.Usage(ctx), "no license")
	assert.Equal(t, 1, e.count(t, setUp), "an installation with an account is set up")
	var users, agents int
	var at time.Time
	require.NoError(t, e.sys.QueryRow(ctx, "SELECT active_users, active_agents, usage_at FROM installation").Scan(&users, &agents, &at))
	assert.Equal(t, [2]int{3, 2}, [2]int{users, agents}, "distinct people and agents within 30 days, every organization")
	assert.True(t, at.Equal(e.now), "usage_at")
	assert.Empty(t, e.mails(), "no limits without a license")

	e.store(t, func(p *license.Payload) { p.Limits = license.Limits{ActiveUsers: 3, ActiveAgents: 2} })
	require.NoError(t, e.jobs.Usage(ctx))
	assert.Empty(t, e.mails(), "usage equal to the limits")

	owner := e.email(t, e.f.OwnerID)
	e.store(t, func(p *license.Payload) { p.Limits = license.Limits{ActiveAgents: 1} })
	require.NoError(t, e.jobs.Usage(ctx))
	assert.Equal(t, []dbtest.Mail{{To: owner, Template: "license_over_limit", Data: map[string]string{"active_users": "3", "limit_users": "no limit",
		"active_agents": "2", "limit_agents": "1", "url": "https://w.example/settings/license"}}},
		e.mails(), "agents over their limit; an owner of two organizations gets one mail")

	e.store(t, func(p *license.Payload) { p.Limits = license.Limits{ActiveUsers: 1} })
	require.NoError(t, e.jobs.Usage(ctx))
	assert.Equal(t, []dbtest.Mail{{To: owner, Template: "license_over_limit", Data: map[string]string{"active_users": "3", "limit_users": "1",
		"active_agents": "2", "limit_agents": "no limit", "url": "https://w.example/settings/license"}}},
		e.mails(), "people over their limit")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM license WHERE over_limit_notified_at = $1", e.now))

	require.NoError(t, e.jobs.Usage(ctx))
	assert.Empty(t, e.mails(), "at most one mail a week")
	e.exec(t, "UPDATE license SET over_limit_notified_at = $1", e.now.Add(-system.MailEvery))
	require.NoError(t, e.jobs.Usage(ctx))
	assert.Len(t, e.mails(), 1, "a week after the last mail")

	e.store(t, func(p *license.Payload) { p.Limits = license.Limits{} })
	require.NoError(t, e.jobs.Usage(ctx))
	assert.Empty(t, e.mails(), "0 is no limit")

	// The days are UTC days of the job's clock, in whatever zone it tells the time.
	y, m, d := e.now.Date()
	for _, step := range []struct {
		later int
		want  [2]int
	}{{0, [2]int{3, 2}}, {1, [2]int{2, 2}}, {100, [2]int{0, 0}}} {
		*e.clock = time.Date(y, m, d+step.later, 23, 0, 0, 0, time.UTC).In(time.FixedZone("east", 14*60*60))
		require.NoError(t, e.jobs.Usage(ctx))
		require.NoError(t, e.sys.QueryRow(ctx, "SELECT active_users, active_agents FROM installation").Scan(&users, &agents))
		assert.Equal(t, step.want, [2]int{users, agents}, "%d days later", step.later)
	}
}

func TestLicenseJobs(t *testing.T) {
	e := newJobEnv(t)
	assert.Equal(t, "license.check", system.LicenseCheckArgs{}.Kind())
	assert.Equal(t, "license.usage", system.LicenseUsageArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, system.LicenseCheckArgs{}.InsertOpts().Queue)
	assert.Equal(t, jobs.QueueMaintenance, system.LicenseUsageArgs{}.InsertOpts().Queue)
	t0 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, t0.Add(24*time.Hour), system.LicenseJobSchedule.Next(t0))

	workers := river.NewWorkers()
	periodic := system.RegisterLicenseJobs(workers, e.jobs)
	require.Len(t, periodic, 2)
	c, err := jobs.NewClient(e.pool, workers, periodic, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.True(t, c.PeriodicJobs().RemoveByID("license.check"))
	assert.True(t, c.PeriodicJobs().RemoveByID("license.usage"))
}

func TestLicenseJobsRunOnStart(t *testing.T) {
	e := newJobEnv(t)
	exp := e.now.AddDate(0, 0, 20)
	e.store(t, func(p *license.Payload) { p.ExpiresAt = exp })
	e.exec(t, "UPDATE license SET state = 'valid'")
	workers := river.NewWorkers()
	c, err := jobs.NewClient(e.pool, workers, system.RegisterLicenseJobs(workers, e.jobs), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, c.Start(ctx))
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.Stop(stop)
	})

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var state string
		var used bool
		err := e.sys.QueryRow(context.Background(), `SELECT l.state, i.usage_at IS NOT NULL
			FROM license l, installation i`).Scan(&state, &used)
		assert.NoError(c, err)
		assert.Equal(c, "warning", state)
		assert.True(c, used)
	}, 5*time.Second, 50*time.Millisecond, "both jobs run when the client starts")
}
