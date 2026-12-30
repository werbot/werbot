package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/version"
	"github.com/werbot/werbot/internal/tenancy"
)

// noticeOrgs are the organizations of the queued gateway.version_notice jobs.
func noticeOrgs(t *testing.T, sys *pgxpool.Pool) []uuid.UUID {
	t.Helper()
	rows, err := sys.Query(t.Context(), "SELECT (args->>'org_id')::uuid FROM river_job WHERE kind = 'gateway.version_notice'")
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return out
}

// seenInstance adds an instance of a new pool of org with version v last seen ago ago.
func seenInstance(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, v, ago string) {
	t.Helper()
	inst := dbtest.Instance(t, pool, org, dbtest.Gateway(t, pool, org, uuid.NewString()))
	_, err := dbtest.SystemPool(t, pool).Exec(t.Context(),
		"UPDATE gateway_instance SET version = $2, last_seen_at = now() - $3::interval WHERE id = $1", inst, v, ago)
	require.NoError(t, err)
}

// serverVersion makes v the version of the server for the test.
func serverVersion(t *testing.T, v string) {
	t.Helper()
	prev := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = prev })
}

// The fan-out queues one job per organization with an outdated gateway seen
// lately, in pages, and none twice while the first is live.
func TestVersionNoticeFanout(t *testing.T) {
	assert.True(t, tenancy.SystemJobs["gateway.version_fanout"], "the fan-out runs without an organization")
	assert.Equal(t, "gateway.version_fanout", VersionFanoutArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, VersionFanoutArgs{}.InsertOpts().Queue)

	serverVersion(t, "1.5.0")
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	var outdated []uuid.UUID
	for _, v := range []string{"1.3.0", "1.1.0", "dev", "1.2.0", "1.0.0"} {
		org := dbtest.Org(t, pool)
		seenInstance(t, pool, org, v, "1 hour")
		outdated = append(outdated, org)
		seenInstance(t, pool, dbtest.Org(t, pool), "1.5.0", "1 hour") // current
	}
	seenInstance(t, pool, dbtest.Org(t, pool), "1.1.0", "8 days") // gone for over a week
	dbtest.Org(t, pool)                                           // no gateway
	mixed := dbtest.Org(t, pool)
	seenInstance(t, pool, mixed, "1.5.0", "1 hour")
	seenInstance(t, pool, mixed, "1.3.0", "1 hour") // one outdated instance is enough
	outdated = append(outdated, mixed)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{}) // insert only
	require.NoError(t, err)

	require.NoError(t, fanOut(t.Context(), pool, client, 3), "pages of 3 organizations with a seen instance")
	assert.ElementsMatch(t, outdated, noticeOrgs(t, sys))
	require.NoError(t, fanOut(t.Context(), pool, client, 3))
	assert.Len(t, noticeOrgs(t, sys), len(outdated), "a repeat while the jobs are live queues nothing")

	_, err = sys.Exec(t.Context(), "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE kind = 'gateway.version_notice'")
	require.NoError(t, err)
	require.NoError(t, fanOut(t.Context(), pool, client, 1000))
	assert.Len(t, noticeOrgs(t, sys), 2*len(outdated), "the next day queues them again")
}

// A server whose own version is no goal for the letter queues nothing: no
// version policy (a development build), a development build with the
// operator's minimum, and a server below that minimum.
func TestVersionNoticeFanoutNoGoal(t *testing.T) {
	pool, _ := dbtest.New(t) // version.Version is "dev"
	sys := dbtest.SystemPool(t, pool)
	seenInstance(t, pool, dbtest.Org(t, pool), "1.3.0", "1 hour")
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{}) // insert only
	require.NoError(t, err)
	fan := func(server, minimum string) int {
		serverVersion(t, server)
		_, err := sys.Exec(t.Context(), "UPDATE installation SET gateway_min_version = $1", minimum)
		require.NoError(t, err)
		require.NoError(t, fanOut(t.Context(), pool, client, 10))
		return len(noticeOrgs(t, sys))
	}
	assert.Zero(t, fan("dev", ""), "no policy")
	assert.Zero(t, fan("dev", "1.4.0"), "a development server with a minimum")
	assert.Zero(t, fan("1.3.0", "1.9.0"), "a server below its minimum")
	assert.Equal(t, 1, fan("1.5.0", "1.4.0"), "control: the same organization on a release server")
}

// The periodic fan-out starts with the server and reaches the letter: an
// organization with an outdated gateway gets it, one with a current gateway nothing.
func TestVersionNoticeFanoutEndToEnd(t *testing.T) {
	serverVersion(t, "1.5.0")
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	ownerA, ownerB := dbtest.User(t, pool, a, "owner"), dbtest.User(t, pool, b, "owner")
	_, err := sys.Exec(t.Context(), "UPDATE users SET email = CASE id WHEN $1 THEN 'owner@a.example.test' ELSE 'owner@b.example.test' END WHERE id IN ($1, $2)", ownerA, ownerB)
	require.NoError(t, err)
	seenInstance(t, pool, a, "1.3.0", "1 hour")
	seenInstance(t, pool, b, "1.5.0", "1 hour")

	mails := &dbtest.Mails{}
	workers := river.NewWorkers()
	inventory.RegisterVersionNotice(workers, inventory.NewVersionNotices(pool, mails, "https://werbot.example.test"))
	periodic := registerVersionFanout(workers, pool)
	require.Len(t, periodic, 1)
	log := slog.New(slog.DiscardHandler)
	c, err := jobs.NewClient(pool, workers, periodic, log, tenancy.Middleware(tenancy.SystemJobs, log))
	require.NoError(t, err)
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Stop(context.WithoutCancel(t.Context())) })

	require.Eventually(t, func() bool { return len(mails.Sent()) > 0 }, 20*time.Second, 50*time.Millisecond)
	assert.Equal(t, []string{"owner@a.example.test"}, mails.To("gateway_version_notice"))
	assert.Equal(t, []uuid.UUID{a}, noticeOrgs(t, sys), "only the organization with an outdated gateway got a job")
	assert.True(t, c.PeriodicJobs().RemoveByID("gateway.version_fanout"))
}
