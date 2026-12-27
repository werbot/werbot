package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestInvitedOwnerQueues: an invited owner for whom the plan has no place asks whether
// there is an owner in the queue of the owners, before a membership is locked.
func TestInvitedOwnerQueues(t *testing.T) {
	s := newLimitStand(t)
	org := createOrg(t, s.svc, "New", uuid.Nil)
	boss := seedUser(t, s.pool, org, "boss", principal.RoleOwner)
	s.setLimit(org, 0)
	setInstanceAdmin(t, s.pool, userIDByLogin(t, s.pool, "alice"), true)
	var raw string
	require.NoError(t, asInstance(s.alice, s.svc, func(tx pgx.Tx) (err error) {
		raw, err = issueToken(t.Context(), newStore(tx), tokenInvite, tokenClaims{OrgID: &org, Email: "bob@example.com", Role: principal.RoleOwner})
		return err
	}))
	err := lockedDuring(t, s.pool, func() error { return s.accept(raw, "bob") }, "the membership is free",
		lock("SELECT pg_advisory_xact_lock_shared(support_end_queue($1, $2))", org, boss), func(tx pgx.Tx) error {
			assert.Equal(t, 1, count(t, s.pool, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`), "it waits for the start of the owner")
			return lock("SELECT FROM membership WHERE user_id = $1 FOR UPDATE NOWAIT", boss)(tx)
		})
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	assert.False(t, s.isMember(org, "bob"))
}
