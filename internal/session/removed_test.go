package session_test

import (
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// remove is one step of the removal of instances of A.
func (e termEnv) remove(t *testing.T, known []uuid.UUID, instances ...uuid.UUID) (left []uuid.UUID, wait bool) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.OrgID, e.a.OwnerID, func(tx pgx.Tx) (err error) {
		left, wait, err = e.svc.EndOnInstances(t.Context(), tx, e.a.OrgID, instances, known)
		return err
	}))
	return left, wait
}

func (e termEnv) recorded(t *testing.T, id uuid.UUID) {
	t.Helper()
	e.exec(t, "INSERT INTO recording (session_id, org_id, store, format) SELECT id, org_id, 'fs', 'asciicast' FROM session WHERE id = $1", id)
}

// TestEndOnInstances: the sessions of a removed instance are asked to end once each and
// stay unfinished until the end and the recording are there. Only a connected instance is
// waited for. Other instances and organizations are not touched.
func TestEndOnInstances(t *testing.T) {
	e := newTermEnv(t)
	neighbour := dbtest.Instance(t, e.pool, e.a.OrgID, e.a.GatewayID)
	other, ended, old, whole, inB := e.a.StartSession(t, e.pool, e.a.MemberID), e.a.StartSession(t, e.pool, e.a.MemberID),
		e.a.StartSession(t, e.pool, e.a.MemberID), e.a.StartSession(t, e.pool, e.a.MemberID), e.b.StartSession(t, e.pool, e.b.MemberID)
	e.exec(t, "UPDATE session SET gateway_instance_id = $2 WHERE id = $1", other, neighbour)
	e.exec(t, "UPDATE session SET kind = 'stream' WHERE id = $1", e.foreign) // not recorded
	for id, age := range map[uuid.UUID]string{ended: "23 hours", old: "25 hours", whole: "1 hour"} {
		e.exec(t, "UPDATE session SET ended_at = now() - $2::interval, end_reason = 'closed' WHERE id = $1", id, age)
	}
	for _, id := range []uuid.UUID{e.mine, ended, old, whole} {
		e.recorded(t, id)
	}
	e.exec(t, "UPDATE recording SET verified_at = now() WHERE session_id = $1", whole)
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now()")
	before := e.ofB(t)

	left, wait := e.remove(t, nil, e.a.InstanceID)
	assert.ElementsMatch(t, []uuid.UUID{e.mine, e.foreign, ended}, left, "with the recording of the last day that is not complete, not with an old one")
	assert.True(t, wait)
	assert.Equal(t, []string{"session.terminate system"}, e.events(t, e.mine))
	assert.ElementsMatch(t, []uuid.UUID{e.mine, e.foreign}, e.settle(t, e.mine, e.foreign), "the gateway hears it with every heartbeat")
	left, _ = e.remove(t, left, e.a.InstanceID)
	assert.Len(t, left, 3)
	assert.Equal(t, []string{"session.terminate system"}, e.events(t, e.mine), "one request, one event")

	for _, id := range []uuid.UUID{e.mine, e.foreign} {
		require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, id, "terminated", nil, nil))
	}
	left, wait = e.remove(t, left, e.a.InstanceID)
	assert.ElementsMatch(t, []uuid.UUID{e.mine, ended}, left, "the recordings are not there yet")
	assert.True(t, wait)
	e.exec(t, "UPDATE recording SET verified_at = now() WHERE session_id = $1", e.mine)
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '46 seconds' WHERE id = $1", e.a.InstanceID)
	left, wait = e.remove(t, left, e.a.InstanceID)
	assert.Equal(t, []uuid.UUID{ended}, left)
	assert.False(t, wait, "nobody to wait for: the gateway is away")
	e.exec(t, "UPDATE recording SET verified_at = now() WHERE session_id = $1", ended)
	left, wait = e.remove(t, left, e.a.InstanceID)
	assert.Empty(t, left)
	assert.False(t, wait)

	assert.Equal(t, "open", e.state(t, other))
	assert.Empty(t, e.events(t, other))
	assert.Equal(t, before, e.ofB(t))
	assert.Equal(t, "open", e.state(t, inB))
}

// TestEndOnInstancesFirstPart: the storage was down all the time, so nothing of a recording
// has arrived and it has no row: the session counts all the same. One that is not recorded
// does not, nor one that maybe never ran, nor one whose recording is known to be incomplete.
func TestEndOnInstancesFirstPart(t *testing.T) {
	e := newTermEnv(t)
	ended := func(set string) uuid.UUID {
		id := e.a.StartSession(t, e.pool, e.a.MemberID)
		e.exec(t, "UPDATE session SET ended_at = now() - interval '1 hour', end_reason = 'closed', kind = 'exec' WHERE id = $1", id)
		e.exec(t, "UPDATE session SET "+set+" WHERE id = $1", id)
		return id
	}
	terminal, exec := ended("kind = 'terminal'"), ended("end_reason = 'recording_unavailable'")
	child := ended("kind = 'stream', parent_id = '" + e.mine.String() + "'") // a child is always recorded
	ended("kind = 'stream'")
	ended("end_reason = 'gateway_lost'")
	ended("end_reason = 'module_unavailable'")
	ended("ended_at = now() - interval '25 hours'")
	half := ended("kind = 'terminal'")
	e.recorded(t, half)
	e.exec(t, "UPDATE recording SET incomplete_at = now()")
	left, _ := e.remove(t, nil, e.a.InstanceID)
	assert.ElementsMatch(t, []uuid.UUID{e.mine, e.foreign, terminal, exec, child}, left)
	require.NoError(t, e.svc.End(t.Context(), e.a.OrgID, e.a.InstanceID, e.mine, "terminated", nil, nil))
	left, _ = e.remove(t, left, e.a.InstanceID)
	assert.Contains(t, left, e.mine, "it ended, and its recording has not begun to arrive")
}

// TestEndRemoved: what a deleted instance did not confirm ends at once with
// gateway_removed; the sessions of an instance that is only silent stay.
func TestEndRemoved(t *testing.T) {
	e := newTermEnv(t)
	silent := e.a.StartSession(t, e.pool, e.a.MemberID)
	e.exec(t, "UPDATE session SET gateway_instance_id = $2 WHERE id = $1", silent, e.a.OtherInstanceID)
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '1 day', created_at = now() - interval '2 days'")
	inB := e.b.StartSession(t, e.pool, e.b.MemberID)
	e.exec(t, "DELETE FROM gateway_instance WHERE id = ANY($1)", []uuid.UUID{e.a.InstanceID, e.b.InstanceID})
	require.NoError(t, e.svc.EndRemoved(t.Context(), e.a.OrgID))
	var reason string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT end_reason FROM session WHERE id = $1", e.mine).Scan(&reason))
	assert.Equal(t, "gateway_removed", reason)
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT data->>'reason' FROM audit_event WHERE action = 'session.end' AND data->>'session_id' = $1", e.mine.String()).Scan(&reason))
	assert.Equal(t, "gateway_removed", reason)
	assert.Equal(t, "open", e.state(t, silent))
	assert.Equal(t, "open", e.state(t, inB))
	_, err := e.svc.EndLost(t.Context(), session.EndLostAfter)
	require.NoError(t, err)
	assert.Equal(t, "lost", e.state(t, silent))
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT end_reason FROM session WHERE id = $1", silent).Scan(&reason))
	assert.Equal(t, "gateway_lost", reason)
}

// TestRemovingTakesNoSession: an instance that somebody removes takes no session, and
// nobody is sent to it, for 30 seconds: then a removal that a server did not finish is
// over. The time moves in the row.
func TestRemovingTakesNoSession(t *testing.T) {
	e := newTermEnv(t)
	e.exec(t, "UPDATE gateway SET relay = true")
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now(), connectors = $1", []string{"ssh", session.RelayCapability})
	var resource string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT name FROM resource WHERE id = $1", e.a.ResourceID).Scan(&resource))
	p := principal.Principal{UserID: e.a.MemberID, OrgID: e.a.OrgID, Role: principal.RoleMember}
	tries := map[string]func() error{
		"start": func() error {
			_, err := e.svc.Start(t.Context(), session.Start{OrgID: e.a.OrgID, UserID: e.a.MemberID, ResourceID: e.a.ResourceID, GatewayID: e.a.GatewayID, InstanceID: e.a.InstanceID,
				ClientIP: netip.MustParseAddr("10.0.0.1")})
			return err
		},
		"web terminal": func() error {
			_, err := e.svc.CreateTerminalTicket(t.Context(), p, resource, 80, 24, uuid.New())
			return err
		},
		"relay": func() error { _, err := e.svc.CreateRelayTicket(t.Context(), p, e.a.GatewayID, uuid.New()); return err },
	}
	for _, step := range []struct {
		removing string
		open     bool
	}{{"NULL", true}, {"now()", false}, {"now() - interval '29 seconds'", false}, {"now() - interval '31 seconds'", true}} {
		e.exec(t, "UPDATE gateway_instance SET removing_at = "+step.removing+" WHERE id = $1", e.a.InstanceID)
		for name, try := range tries {
			err := try()
			if step.open {
				assert.NoError(t, err, "%s, %s", name, step.removing)
				continue
			}
			assert.Error(t, err, "%s, %s", name, step.removing)
			if name == "start" {
				assert.ErrorIs(t, err, session.ErrInstanceRemoving)
				assert.ErrorIs(t, err, apperr.ErrUnavailable, "the person reads: try again later")
			}
		}
	}
}
