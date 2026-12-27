//go:build unix

package app

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// sessionsOf is how many sessions the list of the gateways gives instance id.
func (s *lostStand) sessionsOf(t *testing.T, id uuid.UUID) int32 {
	t.Helper()
	res, err := s.api.gws.ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	for _, g := range res.Msg.GetGateways() {
		for _, in := range g.GetInstances() {
			if in.GetId() == id.String() {
				return in.GetActiveSessions()
			}
		}
	}
	t.Fatalf("instance %s is not in the list", id)
	return 0
}

// another puts s behind one more gateway instance, with a link of its own.
func (s *lostStand) another(t *testing.T) *lostStand {
	t.Helper()
	token, err := s.api.gws.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: s.gatewayID.String()}))
	require.NoError(t, err)
	s.token = token.Msg.GetToken() // the first one is spent
	next := *s
	next.addr, next.link = next.gatewayBehind(t)
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id FROM gateway_instance ORDER BY created_at DESC LIMIT 1").Scan(&next.instance))
	return &next
}

// removed deletes the instance of s, whose three sessions of p end for reason, and returns
// how long that took. The journal and the answer agree on unconfirmed.
func (s *lostStand) removed(t *testing.T, p *lostPerson, unconfirmed int32, reason string) time.Duration {
	t.Helper()
	require.EqualValues(t, 3, s.sessionsOf(t, s.instance))
	start := time.Now()
	res, err := s.api.gws.DeleteGatewayInstance(t.Context(), connect.NewRequest(&werbotv1.DeleteGatewayInstanceRequest{Id: s.instance.String()}))
	took := time.Since(start)
	require.NoError(t, err)
	assert.Equal(t, unconfirmed, res.Msg.GetSessionsUnconfirmed())
	assert.Equal(t, 3, s.count(t, "SELECT count(*) FROM session WHERE id = ANY($1) AND ended_at IS NOT NULL AND end_reason = $2", p.ids, reason),
		"over in the list as soon as the answer is there")
	total, away := s.active(t)
	assert.Zero(t, total)
	assert.Zero(t, away)
	assert.Equal(t, 1, s.count(t, `SELECT count(*) FROM audit_event WHERE action = 'gateway.instance.delete' AND target_id = $1
		AND data->'sessions' = '3' AND data->'sessions_unconfirmed' = to_jsonb($2::int) AND data ? 'gateway_id'`, s.instance.String(), unconfirmed))
	return took
}

// TestE2ERemoveGateway: the removal of an instance ends its sessions first, with their ends
// and recordings at the server. A gateway that does not answer holds it for less than ten
// seconds, one that is away not at all; the answer and the journal say so.
func TestE2ERemoveGateway(t *testing.T) {
	s := newLostStand(t)
	p := s.person(t)
	assert.Less(t, s.removed(t, p, 0, "terminated"), 7*time.Second)
	assert.Equal(t, 2, s.count(t, "SELECT count(*) FROM recording WHERE session_id = ANY($1) AND verified_at IS NOT NULL AND manifest_signature IS NOT NULL", p.ids))
	assert.Zero(t, s.count(t, "SELECT count(*) FROM recording WHERE session_id = ANY($1) AND verified_at IS NULL", p.ids))
	for i, use := range p.uses {
		require.Error(t, use(), "session %d", i)
	}
	for _, id := range p.ids {
		assert.Equal(t, []string{"session.start", "session.terminate", "session.end"}, s.actions(t, id))
	}

	silent := s.another(t)
	p = silent.person(t)
	silent.link.silent.Store(true)
	took := silent.removed(t, p, 3, "gateway_removed")
	assert.Greater(t, took, 7*time.Second)
	assert.Less(t, took, 10*time.Second)
	silent.goOn(t, "the gateway has not heard of it", p)

	away := s.another(t)
	p = away.person(t)
	away.link.silent.Store(true)
	away.silentFor(t, 50*time.Second)
	assert.Less(t, away.removed(t, p, 3, "gateway_removed"), 5*time.Second)
}
