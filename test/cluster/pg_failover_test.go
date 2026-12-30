//go:build cluster

package cluster

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// Limits after the promotion, and the periodic job that is waited for.
const (
	failoverMax  = 30 * time.Second
	periodicMax  = failoverMax + 90*time.Second
	periodicKind = "support.expire" // every minute
)

// werbotServices are the containers with a Werbot process.
var werbotServices = []string{"server1", "server2", "web1", "web2", "gw1", "gw2"}

// TestScenarioPostgresFailover: the standby takes over from a primary that stops, then
// from one that vanishes from the network without closing a connection. Each time new
// sessions are refused until the promotion and leave no row, an open one goes on, and
// Werbot works with the new primary without a restart. For the servers it is the same
// installation, also at their next start. The second takeover brings the database back
// to the service postgres of the other scenarios.
func TestScenarioPostgresFailover(t *testing.T) {
	st.Healthy(t)
	ctx := context.Background()
	t.Cleanup(leavePostgresHA(t))
	st.files = append(slices.Clone(st.files), filepath.Join(standDir, "pg-ha.yaml"))
	st.Healthy(t)

	stopped := t.Run("the primary stops", func(t *testing.T) {
		failover(t, "pg-standby", func(t *testing.T) {
			_, err := st.Compose(ctx, "stop", "postgres")
			require.NoError(t, err)
		})
	})
	if !stopped {
		return // no primary to go on with
	}
	_, err := st.Compose(ctx, "rm", "-f", "-s", "-v", "postgres") // it comes back empty and copies the new primary
	require.NoError(t, err)
	_, err = st.Compose(ctx, "up", "-d", "--wait", "postgres")
	require.NoError(t, err)

	t.Run("the primary vanishes", func(t *testing.T) {
		failover(t, "postgres", func(t *testing.T) { unplug(t, "pg-standby") })
	})
}

// leavePostgresHA returns the cleanup of the scenario: the stand without pg-ha.yaml on
// the service postgres, whatever has failed before, and target with its name.
func leavePostgresHA(t *testing.T) func() {
	files := st.files
	return func() {
		ctx := context.Background()
		if t.Failed() { // the containers go now, and their logs with them
			logs, _ := st.Compose(ctx, "logs", "--no-color", "--timestamps", "--tail=400", "server1", "server2", "postgres", "pg-standby")
			t.Log(logs)
		}
		_, err := st.Compose(ctx, "rm", "-f", "-s", "-v", "pg-standby")
		assert.NoError(t, err)
		st.files = files
		_, err = st.Compose(ctx, "up", "-d", "--wait", "postgres")
		assert.NoError(t, err)
		usePostgres(t, "postgres")
		_, err = st.DB.Exec(ctx, "SELECT CASE WHEN pg_is_in_recovery() THEN pg_promote() END")
		assert.NoError(t, err)
		st.Healthy(t)
		assert.NoError(t, renameTarget("target"))
	}
}

// failover makes the standby service the primary after lose has taken the old one away,
// and requires that Werbot works with it within failoverMax after the promotion.
func failover(t *testing.T, service string, lose func(*testing.T)) {
	ctx := context.Background()
	marks, line, processes := installationMarks(t), timeline(t), processStarts(t)
	sh := OpenShell(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+target"))
	sh.Mark(t, "before")
	id := st.OpenSessionOn(t, "gw1")
	accesses := openAccesses(t)
	caughtUp(t)
	usePostgres(t, service)
	lost := dbNow(t)

	lose(t)
	gone := time.Now()
	for _, port := range []int{2201, 2202} {
		requireNotReady(t, port)
	}
	sh.Mark(t, "no-primary")

	var ok bool
	require.NoError(t, st.DB.QueryRow(ctx, "SELECT pg_promote()").Scan(&ok))
	require.True(t, ok, "pg_promote")
	promoted, t0 := dbNow(t), time.Now()
	t.Logf("promoted %s after the primary was lost", t0.Sub(gone).Round(time.Millisecond))
	requireTakenAway(t, accesses, t0)
	requireRecovered(t, t0)
	requirePeriodicJob(t, promoted)
	sh.Mark(t, "new-primary")
	held(t, false)
	assert.Equal(t, processes, processStarts(t), "no Werbot process has started again")

	_, err := st.Compose(ctx, "restart", "server1", "server2")
	require.NoError(t, err)
	require.NoError(t, poll(ctx, RestoreMax, func(ctx context.Context) error { return st.ready(ctx, "server1", "server2") }))
	held(t, false)
	assert.Equal(t, marks, installationMarks(t), "the marks of the installation")
	assert.Greater(t, timeline(t), line, "the timeline of the new primary")
	require.NoError(t, poll(ctx, RestoreMax, st.poolOnline))
	sh.Mark(t, "servers-restarted")
	sh.Exit(t)
	st.WaitEnded(t, id, "closed", UploadDrain)
	st.WaitVerified(t, id, UploadDrain)

	var partial int
	require.NoError(t, st.DB.QueryRow(ctx, `SELECT count(*) FROM session
		WHERE started_at >= $1 AND (started_at < $2 OR gateway_instance_id IS NULL)`, lost, promoted).Scan(&partial))
	assert.Zero(t, partial, "rows of the refused sessions")
}

// requireRecovered requires within failoverMax after t0: both servers ready, both gateways
// online, a new session on each, and a changed resource there by its NOTIFY.
func requireRecovered(t *testing.T, t0 time.Time) {
	t.Helper()
	within(t, t0, "servers ready", func(ctx context.Context) error { return st.ready(ctx, "server1", "server2") })
	within(t, t0, "gateways online", st.poolOnline)
	within(t, t0, "new sessions", func(context.Context) error { return opensOnBoth("target") })
	within(t, t0, "resource changed", func(context.Context) error { return renameTarget("target-moved") })
	within(t, t0, "change at the gateways", func(context.Context) error { return opensOnBoth("target-moved") })
	// the first change may have come with the snapshots of the new LISTEN, this one needs the NOTIFY
	require.NoError(t, renameTarget("target"))
	require.Eventually(t, func() bool { return opensOnBoth("target") == nil }, BindingPropagation, 50*time.Millisecond, "the next change")
}

// within polls cond until it holds, failoverMax after t0 at the latest, and logs when it did.
func within(t *testing.T, t0 time.Time, what string, cond func(context.Context) error) {
	t.Helper()
	require.NoError(t, poll(context.Background(), failoverMax-time.Since(t0), cond), what)
	t.Logf("%s %s after the promotion", what, time.Since(t0).Round(time.Millisecond))
}

// requirePeriodicJob requires a job periodicKind that was queued after promoted and is
// completed within periodicMax after it.
func requirePeriodicJob(t *testing.T, promoted time.Time) {
	t.Helper()
	var done time.Time
	require.NoError(t, poll(context.Background(), periodicMax, func(ctx context.Context) error {
		return st.DB.QueryRow(ctx, `SELECT finalized_at FROM river_job
			WHERE kind = $1 AND state = 'completed' AND created_at > $2 ORDER BY finalized_at LIMIT 1`, periodicKind, promoted).Scan(&done)
	}), "a completed %s", periodicKind)
	took := done.Sub(promoted)
	assert.LessOrEqual(t, took, periodicMax, periodicKind)
	t.Logf("%s completed %s after the promotion", periodicKind, took.Round(time.Millisecond))
}

// requireNotReady requires that the gateway behind port refuses a new session in time.
func requireNotReady(t *testing.T, port int) {
	t.Helper()
	t0 := time.Now()
	out, code := Exec(t, st.Dial(t, st.Addr(t, "nginx", port), "alice+target"), "hostname")
	assert.Equal(t, gatewayNotReady, strings.TrimSpace(out), "a new session without a primary via :%d", port)
	assert.Equal(t, 1, code)
	assert.LessOrEqual(t, time.Since(t0), NotReadyMax, "refusal time")
	t.Logf("refused via :%d after %s", port, time.Since(t0).Round(time.Millisecond))
}

// opensOnBoth opens a session of alice on resource through gw1 and gw2.
func opensOnBoth(resource string) error {
	for _, port := range []int{2201, 2202} {
		addr, err := st.port(context.Background(), "nginx", port)
		if err != nil {
			return err
		}
		if err := st.opens(addr, resource); err != nil {
			return err
		}
	}
	return nil
}

// renameTarget gives the resource target the name name.
func renameTarget(name string) error {
	ctx := context.Background()
	got, err := st.Edge.Resources.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: st.Resources["target"].String()}))
	if err != nil {
		return err
	}
	r := got.Msg.GetResource()
	_, err = st.Edge.Resources.UpdateResource(ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: r.GetId(), Name: name, GatewayId: r.GetGatewayId(), Config: r.GetConfig(),
	}))
	return err
}

// usePostgres points st.DB at service.
func usePostgres(t *testing.T, service string) {
	t.Helper()
	st.DB.Close()
	require.NoError(t, st.connectDB(context.Background(), service))
}

// caughtUp waits until the standby has replayed all that the primary has written so far.
func caughtUp(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var lsn string
	require.NoError(t, st.DB.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&lsn))
	require.Eventually(t, func() bool {
		var ok bool
		err := st.DB.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_stat_replication WHERE replay_lsn >= $1::text::pg_lsn)", lsn).Scan(&ok)
		return err == nil && ok
	}, RestoreMax, 100*time.Millisecond, "the standby has replayed %s", lsn)
}

// unplug takes the container of service off its networks: nobody gets an answer from it
// any more, and nobody is told.
func unplug(t *testing.T, service string) {
	t.Helper()
	ctx := context.Background()
	id, err := st.Compose(ctx, "ps", "-q", service)
	require.NoError(t, err)
	for _, network := range st.Container(t, service).Networks {
		out, err := exec.CommandContext(ctx, "docker", "network", "disconnect", network, strings.TrimSpace(id)).CombinedOutput() //nolint:gosec // fixed binary, names from compose
		require.NoError(t, err, string(out))
	}
}

// installationMarks are the recorded marks of the installation; the number of the
// cluster is among them.
func installationMarks(t *testing.T) string {
	t.Helper()
	var marks, cluster string
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT bound_to::text, (SELECT system_identifier::text FROM pg_control_system())
		FROM installation`).Scan(&marks, &cluster))
	require.Contains(t, marks, cluster)
	return marks
}

// timeline is the timeline on which the primary writes.
func timeline(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT ('x' || left(pg_walfile_name(pg_current_wal_lsn()), 8))::bit(32)::int").Scan(&n))
	return n
}

// processStarts are the start times of the containers with a Werbot process, all running.
func processStarts(t *testing.T) map[string]time.Time {
	t.Helper()
	starts := map[string]time.Time{}
	for _, service := range werbotServices {
		c := st.Container(t, service)
		require.True(t, c.Running, service)
		starts[service] = c.StartedAt
	}
	return starts
}
