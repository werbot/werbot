package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// purged deletes org as the last step of its purge does, and the accounts of users
// that it leaves without an organization.
func (s deletionStand) purged(org uuid.UUID, users ...uuid.UUID) (deleted int, err error) {
	err = dbx.System(s.ctx, s.pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
		if err := orgstate.LockInstallation(s.ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(s.ctx, "DELETE FROM organization WHERE id = $1", org); err != nil {
			return err
		}
		deleted, err = s.svc.DeleteOrphanedAccounts(s.ctx, tx, users)
		return err
	})
	return deleted, err
}

// TestDeleteOrphanedAccounts: of the members of a purged organization those go that
// belong to no other one. A member of another organization stays, also a disabled one
// and its only owner, and so does an instance admin. An account that nobody named
// stays, whatever it belongs to.
func TestDeleteOrphanedAccounts(t *testing.T) {
	s := newDeletionStand(t)
	other := seedOrg(t, s.pool, "Other")
	join := func(user uuid.UUID, role string, disabled bool) {
		t.Helper()
		_, err := s.pool.Exec(t.Context(), `INSERT INTO membership (org_id, user_id, role, disabled_at, disabled_reason)
			VALUES ($1, $2, $3, CASE WHEN $4 THEN now() END, CASE WHEN $4 THEN 'admin' END)`, other, user, role, disabled)
		require.NoError(t, err)
	}
	seed := func(login string) uuid.UUID { return seedUser(t, s.pool, s.org, login, principal.RoleMember) }
	alone, owner, member, disabled, admin, unnamed := seed("alone"), seed("owner"), seed("member"), seed("disabled"), seed("admin"), seed("unnamed")
	join(owner, principal.RoleOwner, false)
	join(member, principal.RoleMember, false)
	join(disabled, principal.RoleMember, true)
	setInstanceAdmin(t, s.pool, admin, true)
	setInstanceAdmin(t, s.pool, owner, true) // so admin is not the last one

	n, err := s.purged(s.org, alone, owner, member, disabled, admin, s.alice, uuid.New())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	for login, stays := range map[string]int{"alone": 0, "alice": 0, "owner": 1, "member": 1, "disabled": 1, "admin": 1, "unnamed": 1} {
		assert.Equal(t, stays, count(t, s.pool, "SELECT count(*) FROM users WHERE login = $1", login), login)
	}
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", unnamed))
	assert.Equal(t, 3, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1", other))
}

// TestOrphanJoinsMeanwhile: alice accepts an invitation while the last step of the purge
// runs: it waits for her and leaves her account.
func TestOrphanJoinsMeanwhile(t *testing.T) {
	s := newDeletionStand(t)
	other := seedOrg(t, s.pool, "Other")
	var n int
	require.NoError(t, lockedDuring(t, s.pool, func() (err error) {
		n, err = s.purged(s.org, s.alice)
		return err
	}, "she joins", func(tx pgx.Tx) error {
		return joinInvited(s.ctx, tx, newStore(tx), s.alice, tokenClaims{OrgID: &other, Email: "alice@example.com", Role: principal.RoleMember})
	}, nothing))
	assert.Zero(t, n)
	assert.True(t, s.exists(t))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", other, s.alice))
}

// TestOrphansWaitForNobodyElse: the purge of an organization does not wait for the
// account of a member who has another one, which a session start there keeps.
func TestOrphansWaitForNobodyElse(t *testing.T) {
	s := newDeletionStand(t)
	other := seedOrg(t, s.pool, "Other")
	member := seedUser(t, s.pool, s.org, "member", principal.RoleMember)
	_, err := s.pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", other, member)
	require.NoError(t, err)
	start, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer start.Rollback(t.Context()) //nolint:errcheck // ends the lock
	_, err = start.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR KEY SHARE", member)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second) // less than the statement timeout
	defer cancel()
	s.ctx = ctx
	n, err := s.purged(s.org, member, s.alice)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}
