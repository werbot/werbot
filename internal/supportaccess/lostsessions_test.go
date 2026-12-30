package supportaccess

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExpireEndsLostSessionsLeft: a session that the server ended because its gateway was
// silent is asked to end too while the gateway may still run it, once.
func TestExpireEndsLostSessionsLeft(t *testing.T) {
	s := newStand(t)
	ended := s.active(t)
	_, err := s.svc.Revoke(t.Context(), owner(s.a.ID, s.a.Owner), ended.ID)
	require.NoError(t, err)
	lost, over := s.liveSession(t, ended), s.liveSession(t, ended)
	const end = "UPDATE session SET ended_at = now(), end_reason = 'gateway_lost', "
	s.exec(t, end+"lost_at = now() WHERE id = $1", lost)
	s.exec(t, end+"lost_at = now(), gateway_instance_id = NULL WHERE id = $1", over)
	s.exec(t, end+"lost_at = NULL WHERE id = $1", s.liveSession(t, ended))
	for range 2 {
		require.NoError(t, s.svc.Expire(t.Context()))
	}
	assert.Equal(t, []uuid.UUID{lost}, one[[]uuid.UUID](t, s, "SELECT array_agg(id) FROM session WHERE terminate_requested_at IS NOT NULL"))
	assert.Equal(t, 1, one[int](t, s, "SELECT count(*) FROM audit_event WHERE action = 'session.terminate'"))
}
