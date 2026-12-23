package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestTemporaryMembershipStays: no change of a membership makes a temporary member
// permanent, a permanent one temporary, or moves the end to later, the role or the person,
// whether as werbot_system or as werbot_app in the organization, by an UPDATE or by
// an INSERT that finds the row. Each refusal has a change of the same row that passes.
func TestTemporaryMembershipStays(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.NewTenant(t, d.login, "a"), dbtest.NewTenant(t, d.login, "b")
	user, request := dbtest.NewSupport(t, d.login, a)
	dbtest.GrantSupport(t, d.login, request)
	other, _ := dbtest.NewSupport(t, d.login, a)
	// Everything but the trigger would let the permanent member have this one.
	ofMember, state := insertSupport(t, sys, a.ID, a.Member, map[string]string{"status": "'active'", "started_at": "now()"})
	require.Empty(t, state)

	// The last $ are ids that a case needs; every statement has all of them.
	const ids = " AND ($3::uuid, $4::uuid) IS NOT NULL"
	args := func(user uuid.UUID) []any { return []any{a.ID, user, other, ofMember} }
	const update = "UPDATE membership SET "
	const upsert = "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member') ON CONFLICT (org_id, user_id) DO UPDATE SET "
	ways := map[string]func(user uuid.UUID, set string) (int64, error){
		"update": func(user uuid.UUID, set string) (int64, error) {
			tag, err := sys.Exec(t.Context(), update+set+" WHERE org_id = $1 AND user_id = $2"+ids, args(user)...)
			return tag.RowsAffected(), err
		},
		"on conflict": func(user uuid.UUID, set string) (int64, error) {
			tag, err := sys.Exec(t.Context(), upsert+set+" WHERE true"+ids, args(user)...)
			return tag.RowsAffected(), err
		},
		"update as werbot_app": func(user uuid.UUID, set string) (int64, error) {
			return d.inOrg(t, a.ID, a.Owner, update+set+" WHERE org_id = $1 AND user_id = $2"+ids, args(user)...)
		},
		"on conflict as werbot_app": func(user uuid.UUID, set string) (int64, error) {
			return d.inOrg(t, a.ID, a.Owner, upsert+set+" WHERE true"+ids, args(user)...)
		},
	}
	const row = "SELECT concat_ws(' ', role, created_at, expires_at, support_request_id) FROM membership WHERE org_id = $1 AND user_id = $2"
	for way, change := range ways {
		for name, c := range map[string]struct {
			user       uuid.UUID
			set, state string
		}{
			"temporary to permanent": {user, "expires_at = NULL, support_request_id = NULL", "23514"},
			"ten years":              {user, "expires_at = now() + interval '10 years'", "23514"},
			"no end":                 {user, "expires_at = 'infinity'", "23514"},
			"both ten years later":   {user, "created_at = now() + interval '10 years', expires_at = now() + interval '10 years'", "23514"},
			"a later begin":          {user, "created_at = membership.created_at + interval '1 minute'", "23514"},
			"a minute more":          {user, "expires_at = membership.expires_at + interval '1 minute'", "23514"},
			"another role":           {user, "role = 'member'", "23503"},
			"another person":         {user, "user_id = $3", "23503"},
			"another request":        {user, "support_request_id = $4", "23514"},
			"permanent to temporary": {a.Member, "expires_at = now() + interval '1 hour', support_request_id = $4", "23514"},
		} {
			before := one[string](t, sys, row, a.ID, c.user)
			_, err := change(c.user, c.set)
			assert.Equal(t, c.state, sqlState(err), "%s: %s", way, name)
			assert.Equal(t, before, one[string](t, sys, row, a.ID, c.user), "%s: %s", way, name)
		}
		for name, c := range map[string]struct {
			user uuid.UUID
			set  string
		}{
			"an earlier end":   {user, "expires_at = membership.expires_at - interval '1 minute'"},
			"all in the past":  {user, "created_at = membership.created_at - interval '3 hours', expires_at = membership.expires_at - interval '3 hours'"},
			"a later member":   {a.Member, "created_at = membership.created_at + interval '1 minute'"},
			"disabled":         {user, "disabled_at = now(), disabled_reason = 'manual'"},
			"role of a member": {a.Member, "role = 'admin'"},
			"member as before": {a.Member, "role = 'member', expires_at = NULL, support_request_id = NULL"},
			"the same request": {user, "support_request_id = membership.support_request_id"},
		} {
			n, err := change(c.user, c.set)
			require.NoError(t, err, "%s: %s", way, name)
			assert.EqualValues(t, 1, n, "%s: %s", way, name)
		}
	}
	assert.Equal(t, 3, one[int](t, sys, "SELECT count(*) FROM membership WHERE org_id = $1", b.ID))
}

// TestMembershipNeedsActiveRequest: only an active request with the same role makes a
// member, and it does not close while the member is there. One transaction ends the
// access in either order.
func TestMembershipNeedsActiveRequest(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	user, request := dbtest.NewSupport(t, d.login, a)
	const insert = "INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id) VALUES ($1, $2, $3, now() + interval '1 hour', $4)"
	const quiet = " ON CONFLICT (org_id, user_id) DO NOTHING"
	refused := func(why, role string) {
		t.Helper()
		for _, sql := range []string{insert, insert + quiet} {
			_, err := sys.Exec(t.Context(), sql, a.ID, user, role, request)
			assert.Equal(t, "23503", sqlState(err), why)
			_, err = d.inOrg(t, a.ID, a.Owner, sql, a.ID, user, role, request)
			assert.Equal(t, "23503", sqlState(err), "%s, as werbot_app", why)
		}
	}
	set := func(status string) string {
		t.Helper()
		_, err := sys.Exec(t.Context(), "UPDATE support_access_request SET status = $2, started_at = now() WHERE id = $1", request, status)
		return sqlState(err)
	}
	for _, status := range []string{"pending", "approved", "denied", "expired", "ended", "revoked"} {
		require.Empty(t, set(status))
		refused(status, "admin")
	}
	require.Empty(t, set("active"))
	refused("the request says admin", "member")

	const end, remove = "UPDATE support_access_request SET status = 'revoked' WHERE id = $1", "DELETE FROM membership WHERE support_request_id = $1"
	for _, order := range [][]string{{end, remove}, {remove, end}} {
		require.Empty(t, set("active"))
		_, err := sys.Exec(t.Context(), insert, a.ID, user, "admin", request)
		require.NoError(t, err, "control")
		for _, status := range []string{"pending", "approved", "denied", "expired", "ended", "revoked"} {
			assert.Equal(t, "23503", set(status), "%s while the member is there", status)
		}
		_, err = sys.Exec(t.Context(), "UPDATE support_access_request SET role = 'member' WHERE id = $1", request)
		assert.Equal(t, "23503", sqlState(err))
		require.NoError(t, pgx.BeginFunc(t.Context(), sys, func(tx pgx.Tx) error {
			for _, sql := range order {
				if _, err := tx.Exec(t.Context(), sql, request); err != nil {
					return err
				}
			}
			return nil
		}))
		assert.Zero(t, one[int](t, sys, "SELECT count(*) FROM membership WHERE user_id = $1", user))
	}
}

// TestTemporaryMembershipLimit: four hours are four hours. An interval with a month
// and minus thirty days passes the check of the request, and in a long month it is a
// day more.
func TestTemporaryMembershipLimit(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a := dbtest.NewTenant(t, pool, "a")
	user, _ := dbtest.NewSupport(t, pool, dbtest.NewTenant(t, pool, "b"))
	request, state := insertSupport(t, sys, a.ID, user, map[string]string{"duration": "'1 mon -30 days 4 hours'", "status": "'active'", "started_at": "now()"})
	require.Empty(t, state, "control")
	for duration, want := range map[string]string{"1 mon -30 days 4 hours": "23514", "4 hours 1 second": "23514", "4 hours": ""} {
		_, err := sys.Exec(t.Context(), `INSERT INTO membership (org_id, user_id, role, created_at, expires_at, support_request_id)
			VALUES ($1, $2, 'member', '2027-01-01', '2027-01-01'::timestamptz + $3::text::interval, $4)`, a.ID, user, duration, request)
		assert.Equal(t, want, sqlState(err), duration)
	}
}
