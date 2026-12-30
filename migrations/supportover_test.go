package migrations_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

const (
	disableMember = "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2"
	signOut       = "UPDATE membership SET sessions_revoked_at = clock_timestamp() WHERE org_id = $1 AND user_id = $2"
	removeMember  = "DELETE FROM membership WHERE org_id = $1 AND user_id = $2"
)

// overStand has the customers a and b, and home, the organization of the people who
// support them.
type overStand struct {
	rlsDB
	sys  *pgxpool.Pool
	a, b dbtest.Tenant
	home uuid.UUID
}

func newOverStand(t *testing.T) overStand {
	t.Helper()
	d := newRLSDB(t)
	return overStand{rlsDB: d, sys: dbtest.SystemPool(t, d.login), a: dbtest.NewTenant(t, d.login, "a"),
		b: dbtest.NewTenant(t, d.login, "b"), home: dbtest.Org(t, d.login)}
}

// supporter is a person of home with an access to tn, for an hour.
func (s overStand) supporter(t *testing.T, tn dbtest.Tenant) (user, request uuid.UUID) {
	t.Helper()
	user, request = dbtest.NewSupport(t, s.login, tn)
	s.member(t, s.home, user)
	dbtest.GrantSupport(t, s.login, request)
	return user, request
}

func (s overStand) member(t *testing.T, org, user uuid.UUID) {
	t.Helper()
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", org, user)
}

func (s overStand) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// access is what the temporary membership of request says: "open", or why it is over.
func (s overStand) access(t *testing.T, request uuid.UUID) string {
	t.Helper()
	return dbtest.SupportState(t, s.login, request)
}

// TestSupportAccessOver: with the first own membership that is disabled or removed or
// whose sign-ins the organization ends, and with the right of an instance admin, all accesses of the person end in the same
// transaction, whoever does it: werbot_app in the scope of the own organization too,
// which neither sees nor is told anything. Nobody else loses an access.
func TestSupportAccessOver(t *testing.T) {
	s := newOverStand(t)
	other, ofOther := s.supporter(t, s.a)
	for name, c := range map[string]struct {
		reason string
		lose   func(user uuid.UUID) (int64, error)
	}{
		"disabled":   {"requester_disabled", func(user uuid.UUID) (int64, error) { return s.inOrg(t, s.home, other, disableMember, s.home, user) }},
		"signed out": {"requester_signed_out", func(user uuid.UUID) (int64, error) { return s.inOrg(t, s.home, other, signOut, s.home, user) }},
		"removed":    {"requester_removed", func(user uuid.UUID) (int64, error) { return s.inOrg(t, s.home, other, removeMember, s.home, user) }},
		"no admin": {"requester_not_admin", func(user uuid.UUID) (int64, error) {
			tag, err := s.sys.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", user)
			return tag.RowsAffected(), err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			user, inA := s.supporter(t, s.a)
			inB, state := insertSupport(t, s.sys, s.b.ID, user, nil)
			require.Empty(t, state)
			dbtest.GrantSupport(t, s.login, inB)
			s.member(t, dbtest.Org(t, s.login), user) // another own organization does not help
			for _, harmless := range []string{"UPDATE users SET name = 'Kim', instance_admin = true WHERE id = $1",
				"UPDATE membership SET role = 'admin' WHERE user_id = $1 AND support_request_id IS NULL"} {
				s.exec(t, harmless, user)
			}
			require.Equal(t, []string{"open", "open"}, []string{s.access(t, inA), s.access(t, inB)}, "control")
			const visible = "SELECT count(*) FROM membership WHERE support_request_id IS NOT NULL OR org_id <> $1"
			require.Zero(t, s.countInOrg(t, s.home, other, visible, s.home), "control: home sees no access")
			events := one[int](t, s.sys, "SELECT count(*) FROM audit_event")

			n, err := c.lose(user)
			require.NoError(t, err)
			assert.EqualValues(t, 1, n, "the answer is about the own row only")
			assert.Equal(t, []string{c.reason, c.reason}, []string{s.access(t, inA), s.access(t, inB)})
			assert.Zero(t, s.countInOrg(t, s.home, other, visible, s.home))
			assert.Equal(t, events, one[int](t, s.sys, "SELECT count(*) FROM audit_event"))
			assert.Equal(t, "open", s.access(t, ofOther))
		})
	}
}

// TestSupportAccessOverKeeps: what does not take the right away ends nothing, and an
// end does not move to a later time.
func TestSupportAccessOverKeeps(t *testing.T) {
	s := newOverStand(t)
	user, inA := s.supporter(t, s.a)
	ofB, state := insertSupport(t, s.sys, s.b.ID, user, nil)
	require.Empty(t, state)
	dbtest.GrantSupport(t, s.login, ofB)

	t.Run("rolled back", func(t *testing.T) {
		stop := errors.New("stop")
		for _, lose := range []string{disableMember, removeMember} {
			require.ErrorIs(t, dbx.InOrg(t.Context(), s.login, s.home, user, func(tx pgx.Tx) error {
				_, err := tx.Exec(t.Context(), lose, s.home, user)
				return errors.Join(err, stop)
			}), stop)
			assert.Equal(t, "open", s.access(t, inA), lose)
		}
	})
	t.Run("the end of another access", func(t *testing.T) {
		n, err := s.inOrg(t, s.b.ID, s.b.Owner, signOut, s.b.ID, user)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		assert.Equal(t, []string{"open", "open"}, []string{s.access(t, inA), s.access(t, ofB)}, "signed out of the customer only")
		n, err = s.inOrg(t, s.b.ID, s.b.Owner, disableMember, s.b.ID, user)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		assert.Equal(t, "open", s.access(t, inA), "disabled")
		dbtest.EndSupport(t, s.login, ofB)
		assert.Equal(t, "open", s.access(t, inA), "removed")
	})
	t.Run("an end that has passed", func(t *testing.T) {
		const end = "SELECT expires_at::text FROM membership WHERE support_request_id = $1"
		s.exec(t, "UPDATE membership SET expires_at = now() - interval '1 minute' WHERE support_request_id = $1", inA)
		before := one[string](t, s.sys, end, inA)
		n, err := s.inOrg(t, s.home, user, disableMember, s.home, user)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		assert.Equal(t, before, one[string](t, s.sys, end, inA))
	})
}

// TestSupportAccessOverOnce: the first loss stays, whatever comes after it.
func TestSupportAccessOverOnce(t *testing.T) {
	s := newOverStand(t)
	const notAdmin = "UPDATE users SET instance_admin = false WHERE id = $2 AND $1::uuid IS NOT NULL"
	for _, c := range []struct{ first, second, reason string }{
		{disableMember, removeMember, "requester_disabled"}, {disableMember, signOut, "requester_disabled"}, {disableMember, notAdmin, "requester_disabled"},
		{signOut, signOut, "requester_signed_out"}, {signOut, disableMember, "requester_signed_out"}, {signOut, removeMember, "requester_signed_out"},
		{notAdmin, removeMember, "requester_not_admin"},
		{"UPDATE membership SET disabled_at = now(), disabled_reason = 'scim', sessions_revoked_at = clock_timestamp() WHERE org_id = $1 AND user_id = $2", signOut, "requester_disabled"},
	} {
		user, inA := s.supporter(t, s.a)
		const row = "SELECT (expires_at, disabled_at, disabled_reason)::text FROM membership WHERE support_request_id = $1"
		s.exec(t, c.first, s.home, user)
		require.Equal(t, c.reason, s.access(t, inA), "%s", c.first)
		was := one[string](t, s.sys, row, inA)
		s.exec(t, c.second, s.home, user)
		assert.Equal(t, was, one[string](t, s.sys, row, inA), "%s, then %s", c.first, c.second)
	}
}

// TestSupportAccessOverRights: the function works for whoever changes the rows and is
// of no other use: nobody but its owner can call it or put it on another table, and
// the policy that it needs is for werbot_owner. Without the rights of the owner, or
// without the policy, the access would stay open.
func TestSupportAccessOverRights(t *testing.T) {
	s := newOverStand(t)
	user, inA := s.supporter(t, s.a)
	for _, role := range []string{"werbot_app", "werbot_system"} {
		assert.False(t, one[bool](t, s.sys, "SELECT has_function_privilege($1, 'support_access_over()', 'EXECUTE')", role), role)
		assert.Equal(t, "42501", sqlState(s.as(t, role, "SELECT support_access_over()")), role)
	}
	assert.True(t, one[bool](t, s.sys, `SELECT prosecdef AND proconfig = ARRAY['search_path=pg_catalog, public, pg_temp'] AND pg_get_userbyid(proowner) = 'werbot_owner'
		FROM pg_proc WHERE proname = 'support_access_over'`))
	n, err := s.inOrg(t, s.home, user, "UPDATE membership SET expires_at = now() WHERE support_request_id = $1", inA)
	require.NoError(t, err)
	assert.Zero(t, n, "werbot_app of home does not reach it")
	require.Equal(t, "open", s.access(t, inA))

	for _, broken := range []string{"ALTER FUNCTION support_access_over() SECURITY INVOKER; GRANT EXECUTE ON FUNCTION support_access_over() TO werbot_app",
		"DROP POLICY support_end ON membership"} {
		s := newOverStand(t)
		user, inA := s.supporter(t, s.a)
		s.ddl(t, broken)
		_, err := s.inOrg(t, s.home, user, disableMember, s.home, user)
		require.NoError(t, err)
		assert.Equal(t, "open", s.access(t, inA), "control: %s", broken)
	}
}

// TestSupportAccessOverOnDelete: an organization goes with all its members, each with
// an access elsewhere, and an account goes with all its memberships.
func TestSupportAccessOverOnDelete(t *testing.T) {
	s := newOverStand(t)
	stays := dbtest.Org(t, s.login)
	var requests []uuid.UUID
	for i := range 20 {
		user, request := s.supporter(t, []dbtest.Tenant{s.a, s.b}[i%2])
		s.member(t, stays, user)
		requests = append(requests, request)
	}
	guest, inHome := dbtest.NewSupport(t, s.login, dbtest.Tenant{ID: s.home, Name: "home"}) // an access to home goes with it
	s.member(t, stays, guest)
	dbtest.GrantSupport(t, s.login, inHome)
	s.exec(t, "DELETE FROM organization WHERE id = $1", s.home)
	for _, request := range requests {
		require.Equal(t, "requester_removed", s.access(t, request))
	}
	assert.Equal(t, 21, one[int](t, s.sys, "SELECT count(*) FROM membership WHERE org_id = $1", stays))

	s.home = stays
	user, request := s.supporter(t, s.a)
	s.member(t, dbtest.Org(t, s.login), user)
	dbtest.EndSupport(t, s.login, request)
	s.exec(t, "DELETE FROM users WHERE id = $1", user)
	assert.Zero(t, one[int](t, s.sys, "SELECT count(*) FROM membership WHERE user_id = $1", user))
}

// TestSupportAccessOverLocksLast: the access is locked after the sign-ins that the
// removal takes away: a switch has the sign-in while it wants the access.
func TestSupportAccessOverLocksLast(t *testing.T) {
	s := newOverStand(t)
	user, inA := s.supporter(t, s.a)
	s.exec(t, "INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES ('x', $1, $2, now() + interval '1 day')", user, s.home)
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), "SELECT FROM user_session WHERE user_id = $1 FOR UPDATE", user)
	require.NoError(t, err)
	login, done := dbtest.LoginPool(t, s.login), make(chan error, 1)
	go func() {
		_, err := s.sys.Exec(context.Background(), removeMember, s.home, user)
		done <- err
	}()
	require.Eventually(t, func() bool {
		return one[int](t, login, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 1
	}, 20*time.Second, 5*time.Millisecond, "it waits")
	assert.True(t, one[bool](t, login, "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, user))
	_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE support_request_id = $1 FOR SHARE NOWAIT", inA)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
	assert.Equal(t, "requester_removed", s.access(t, inA))
}
