package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// TestAccountDeletionDropsBindings: the deletion of an account, by an admin
// or by its owner, removes the bindings of the account in every organization
// and no binding of anybody else.
func TestAccountDeletionDropsBindings(t *testing.T) {
	for name, remove := range deletions {
		t.Run(name, func(t *testing.T) {
			s := newDeletionStand(t)
			other := seedOrg(t, s.pool, "Other")
			bob := seedUser(t, s.pool, other, "bob", principal.RoleOwner)
			_, err := s.pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member'), ($3, $4, 'member')", other, s.alice, s.org, bob)
			require.NoError(t, err)
			for _, org := range []uuid.UUID{s.org, other} {
				for _, user := range []uuid.UUID{s.alice, bob} {
					_, err := s.pool.Exec(t.Context(), `INSERT INTO access_binding (org_id, subject_type, subject_id, label_selector, created_by)
						VALUES ($1, 'user', $2, '{"env": "prod"}', $2)`, org, user)
					require.NoError(t, err)
				}
			}
			bindings := func(org, user uuid.UUID) int {
				return count(t, s.pool, "SELECT count(*) FROM access_binding WHERE org_id = $1 AND subject_id = $2", org, user)
			}
			require.Equal(t, []int{1, 1, 1, 1}, []int{bindings(s.org, s.alice), bindings(other, s.alice), bindings(s.org, bob), bindings(other, bob)})
			require.NoError(t, remove(s))
			require.False(t, s.exists(t))
			assert.Equal(t, []int{0, 0, 1, 1}, []int{bindings(s.org, s.alice), bindings(other, s.alice), bindings(s.org, bob), bindings(other, bob)})
		})
	}
}
