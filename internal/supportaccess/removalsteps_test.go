package supportaccess

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFirstStepEndsSupport: an owner at home removes staff, and an open request of theirs
// holds up the second step of the removal. The support access has ended all the same, with
// the reason of a removal, and the second step changes nothing about it.
func TestFirstStepEndsSupport(t *testing.T) {
	s := newLossStand(t)
	olaf := one[uuid.UUID](t, s, "SELECT id FROM users WHERE name = 'Olaf'")
	r := s.active(t)
	_, err := s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.NoError(t, err, "control")
	remove := func() error { return s.ids.RemoveMember(s.as(olaf), s.staff) }
	ended := func() string {
		return one[string](t, s, "SELECT disabled_reason || ' ' || disabled_at FROM membership WHERE support_request_id = $1", r.ID)
	}
	require.NoError(t, s.system(func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR KEY SHARE", s.home, s.staff)
		require.NoError(t, err)
		require.ErrorContains(t, remove(), "the removal is not finished")
		return nil
	}))
	_, err = s.ids.Membership(t.Context(), s.a.ID, s.staff)
	require.Error(t, err, "over after the first step")
	first := ended()
	assert.Contains(t, first, "requester_removed ")
	require.NoError(t, remove())
	assert.Equal(t, first, ended())
}
