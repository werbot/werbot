package identity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeletionTakesOrganizationFirst: the deletion of an account waits for the
// organization whose deletion that account asked for before it has any row that comes
// later in the lock order (queue.go).
func TestDeletionTakesOrganizationFirst(t *testing.T) {
	for name, remove := range deletions {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			other := seedOrg(t, s.pool, "Other")
			_, err := s.pool.Exec(t.Context(), "UPDATE organization SET deleted_by = $2 WHERE id = $1", other, s.alice)
			require.NoError(t, err)
			require.NoError(t, lockedDuring(t, s.pool, func() error { return remove(s) }, "the deletion has no membership yet",
				lock("SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", other),
				lock("SELECT FROM membership WHERE user_id = $1 FOR UPDATE NOWAIT", s.alice)))
			assert.False(t, s.exists(t))
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM organization WHERE id = $1 AND deleted_by IS NULL", other))
		})
	}
}
