package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrations44Relay: relay stays off for the pools of before 00800 and is
// on for new ones; sessions take the transport relay and stream tickets the
// mode relay, which names no session, resource, command or run; every value
// of before stays valid. Down deletes the relay tickets, turns relay sessions
// into tcp ones, keeps the other rows and restores the checks.
func TestMigrations44Relay(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	f := dbtest.Seed(t, pool)
	sess, ws := f.StartSession(t, pool, f.MemberID), f.StartSession(t, pool, f.MemberID)
	run := dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, f.MemberID, "a44"), 10, 2)
	res, ls := &f.ResourceID, "ls"
	ticket := func(mode string, session, resource, runID *uuid.UUID, command *string) error {
		_, err := pool.Exec(t.Context(), `INSERT INTO stream_ticket (org_id, mode, session_id, resource_id, user_id, gateway_instance_id,
			target_server_id, expires_at, agent_run_id, command)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now() + interval '30 seconds', $8, $9)`,
			f.OrgID, mode, session, resource, f.MemberID, f.InstanceID, uuid.New(), runID, command)
		return err
	}
	transport := func(id uuid.UUID, v string) error {
		_, err := pool.Exec(t.Context(), "UPDATE session SET transport = $2 WHERE id = $1", id, v)
		return err
	}
	earlier := func(when string) {
		t.Helper()
		require.NoError(t, ticket("observe", &sess, nil, nil, nil), when)
		require.NoError(t, ticket("moderate", &sess, nil, nil, nil), when)
		require.NoError(t, ticket("web", nil, res, nil, nil), when)
		require.NoError(t, ticket("exec", nil, res, &run, &ls), when)
		require.NoError(t, ticket("stream", nil, res, &run, nil), when)
		for _, v := range []string{"ws", "internal", "tcp"} {
			require.NoError(t, transport(sess, v), when)
		}
	}
	const relayOn = "SELECT relay FROM gateway WHERE id = $1"

	_, err := pr.DownTo(t.Context(), 785)
	require.NoError(t, err)
	sessionChecks, ticketChecks := constraintDefs(t, pool, "session"), constraintDefs(t, pool, "stream_ticket")
	earlier("before up")
	require.NoError(t, transport(ws, "ws"))
	violates(t, transport(sess, "relay"), "23514", "session_transport_check")
	violates(t, ticket("relay", nil, nil, nil, nil), "23514", "stream_ticket_mode_check")

	_, err = pr.UpTo(t.Context(), 800)
	require.NoError(t, err)
	assert.False(t, one[bool](t, pool, relayOn, f.GatewayID), "a pool of before the upgrade")
	assert.True(t, one[bool](t, pool, relayOn, dbtest.Gateway(t, pool, f.OrgID, "new44")), "a new pool")
	earlier("after up")
	require.NoError(t, transport(sess, "relay"))
	violates(t, transport(sess, "quic"), "23514", "session_transport_check")
	assert.True(t, one[bool](t, pool, "SELECT convalidated FROM pg_constraint WHERE conname = 'session_transport_check'"))
	require.NoError(t, ticket("relay", nil, nil, nil, nil))
	violates(t, ticket("relay", nil, res, nil, nil), "23514", "stream_ticket_check")
	violates(t, ticket("relay", &sess, nil, nil, nil), "23514", "stream_ticket_check")
	violates(t, ticket("relay", nil, nil, &run, nil), "23514", "stream_ticket_check")
	violates(t, ticket("relay", nil, nil, nil, &ls), "23514", "stream_ticket_check")
	violates(t, ticket("quic", nil, nil, nil, nil), "23514", "stream_ticket_mode_check")

	_, err = pr.DownTo(t.Context(), 785)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM stream_ticket WHERE mode = 'relay'"))
	assert.Equal(t, 10, count22(t, pool, "SELECT count(*) FROM stream_ticket"), "the other tickets stay")
	assert.Equal(t, "tcp", one[string](t, pool, "SELECT transport FROM session WHERE id = $1", sess))
	assert.Equal(t, "ws", one[string](t, pool, "SELECT transport FROM session WHERE id = $1", ws), "the other sessions stay")
	assert.Equal(t, sessionChecks, constraintDefs(t, pool, "session"))
	assert.Equal(t, ticketChecks, constraintDefs(t, pool, "stream_ticket"))
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'gateway' AND column_name = 'relay'`))

	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	require.NoError(t, ticket("relay", nil, nil, nil, nil), "up again")
}

// TestMigration00801: the installation has no minimum gateway version until
// the operator sets one as X.Y.Z; down drops the column, a set value too.
func TestMigration00801(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	pr := provider22(t, owner)
	set := func(v string) error {
		_, err := pool.Exec(t.Context(), "UPDATE installation SET gateway_min_version = $1", v)
		return err
	}
	const value = "SELECT gateway_min_version FROM installation"
	assert.Empty(t, one[string](t, pool, value))
	for _, v := range []string{"1.5.0", "", "10.20.30"} {
		require.NoError(t, set(v), "%q", v)
	}
	for _, v := range []string{"v1.5", "1.5", "v1.5.0", "1.5.0-rc1", "1.5.0\n"} {
		violates(t, set(v), "23514", "installation_gateway_min_version_check")
	}
	assert.Equal(t, "10.20.30", one[string](t, pool, value))

	_, err := pr.DownTo(t.Context(), 800)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM information_schema.columns WHERE column_name = 'gateway_min_version'"))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Empty(t, one[string](t, pool, value))
}
