package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestTemporaryMembershipChecks: a membership has an end and a request of the same
// person in the same organization, or neither. No request makes an owner. A
// membership goes with its request.
func TestTemporaryMembershipChecks(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	user, request := dbtest.NewSupport(t, pool, a)
	other, ofOther := dbtest.NewSupport(t, pool, a)
	dbtest.GrantSupport(t, pool, ofOther)
	active := map[string]string{"role": "'admin'", "status": "'active'", "started_at": "now()"}
	ofB, state := insertSupport(t, sys, b.ID, user, active)
	require.Empty(t, state)
	insert := func(values string, args ...any) string {
		t.Helper()
		_, err := sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id) VALUES ($1, $2, "+values+")",
			append([]any{a.ID, user}, args...)...)
		return sqlState(err)
	}
	const members = "SELECT count(*) FROM membership WHERE user_id = $1"
	assert.Equal(t, "23514", insert("'admin', NULL, $3", request), "without an end")
	assert.Equal(t, "23514", insert("'admin', 'infinity', $3", request), "an end that never comes")
	assert.Equal(t, "23514", insert("'admin', now() + interval '1 hour', NULL"), "without a request")
	assert.Equal(t, "23514", insert("'owner', now() + interval '1 hour', $3", request))
	assert.Equal(t, "23503", insert("'admin', now() + interval '1 hour', $3", ofB), "the own request in B")
	assert.Equal(t, "23503", insert("'admin', now() + interval '1 hour', $3", ofOther), "a request of somebody else")
	assert.Equal(t, "23503", insert("'admin', now() + interval '1 hour', $3", uuid.New()), "no request")
	require.Zero(t, one[int](t, sys, members, user))

	dbtest.GrantSupport(t, pool, request)
	require.Equal(t, 1, one[int](t, sys, members, user), "control")
	for _, set := range []string{"expires_at = NULL", "support_request_id = NULL", "expires_at = 'infinity'", "role = 'owner'"} {
		_, err := sys.Exec(t.Context(), "UPDATE membership SET "+set+" WHERE user_id = $1", user)
		assert.Equal(t, "23514", sqlState(err), set)
	}
	_, err := sys.Exec(t.Context(), "DELETE FROM support_access_request WHERE id = $1", request)
	require.NoError(t, err)
	assert.Zero(t, one[int](t, sys, members, user))
	assert.Equal(t, 1, one[int](t, sys, members, other), "a membership goes with its own request only")
	assert.Equal(t, 4, one[int](t, sys, "SELECT count(*) FROM membership WHERE org_id = $1", a.ID))
	assert.Equal(t, 3, one[int](t, sys, "SELECT count(*) FROM membership WHERE org_id = $1", b.ID))
}

// TestSupportRequestKeepsHistory: an account with an open request cannot be deleted,
// neither while the owner decides nor during the access. Once it is closed the
// request stays with the name and without the address.
func TestSupportRequestKeepsHistory(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	user, request := dbtest.NewSupport(t, pool, a)
	other, ofB := dbtest.NewSupport(t, pool, b)
	dbtest.GrantSupport(t, pool, ofB)
	const row = `SELECT concat_ws('|', requested_by, requester_name, requester_email, reason, status) FROM support_access_request WHERE id = $1`
	beforeB := one[string](t, sys, row, ofB)
	remove := func() string {
		t.Helper()
		_, err := sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", user)
		return sqlState(err)
	}
	assert.Equal(t, "23514", remove(), "pending")
	dbtest.GrantSupport(t, pool, request)
	before := one[string](t, sys, row, request)
	assert.Contains(t, before, "@support.example.test", "control")
	assert.Equal(t, "23514", remove(), "active")
	assert.Equal(t, before, one[string](t, sys, row, request))
	assert.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM membership WHERE user_id = $1", user))

	_, err := sys.Exec(t.Context(), "WITH m AS (DELETE FROM membership WHERE support_request_id = $1) UPDATE support_access_request SET status = 'revoked' WHERE id = $1", request)
	require.NoError(t, err)
	assert.Contains(t, one[string](t, sys, row, request), "@support.example.test", "the account is there")
	require.Empty(t, remove())
	assert.Equal(t, "Support of "+a.Name+"||A session does not start|revoked", one[string](t, sys, row, request))
	assert.Equal(t, beforeB, one[string](t, sys, row, ofB))
	assert.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM membership WHERE user_id = $1", other))

	_, err = sys.Exec(t.Context(), "UPDATE support_access_request SET requester_email = 'back@support.example.test' WHERE id = $1", request)
	require.NoError(t, err)
	assert.Empty(t, one[string](t, sys, "SELECT requester_email FROM support_access_request WHERE id = $1", request), "it does not come back")
}

// TestSupportRequestWithoutAddress: the address does not stay as the name, a request
// without an account has none, and an account without a name can be deleted.
func TestSupportRequestWithoutAddress(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a := dbtest.NewTenant(t, pool, "a")
	user, _ := dbtest.NewSupport(t, pool, dbtest.NewTenant(t, pool, "b"))
	for name, want := range map[string]string{"'sam@support.example.test'": "23514", "'Sam@Support.example.test'": "23514", "'Sam'": "", "''": ""} {
		_, state := insertSupport(t, sys, a.ID, user, map[string]string{"status": "'denied'", "requester_name": name})
		assert.Equal(t, want, state, name)
	}
	_, state := insertSupport(t, sys, a.ID, user, map[string]string{"status": "'denied'", "requester_name": "'sam@support.example.test'", "requester_email": "'Sam@support.example.test'"})
	assert.Equal(t, "23514", state)

	_, err := sys.Exec(t.Context(), "DELETE FROM support_access_request WHERE org_id <> $1", a.ID)
	require.NoError(t, err)
	_, err = sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", user)
	require.NoError(t, err)
	const left = "SELECT string_agg(concat_ws('|', requested_by, requester_name, requester_email), ',' ORDER BY requester_name) FROM support_access_request WHERE org_id = $1"
	assert.Equal(t, "|,Sam|", one[string](t, sys, left, a.ID))

	id := one[uuid.UUID](t, sys, `INSERT INTO support_access_request (org_id, requester_name, requester_email, reason, role, duration, status, expires_at)
		VALUES ($1, 'Kim', 'kim@support.example.test', 'ten chars.', 'member', '1 hour', 'denied', now()) RETURNING id`, a.ID)
	assert.Empty(t, one[string](t, sys, "SELECT requester_email FROM support_access_request WHERE id = $1", id))
}

// TestSupportAccessRequestRLS: an organization reads its own requests only and
// changes none: they are its history, and the emergency access counts them.
func TestSupportAccessRequestRLS(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	require.Empty(t, catalogProblems(t, sys))
	a, b := dbtest.NewTenant(t, d.login, "a"), dbtest.NewTenant(t, d.login, "b")
	_, ofA := dbtest.NewSupport(t, d.login, a)
	_, ofB := dbtest.NewSupport(t, d.login, b)
	const count = "SELECT count(*) FROM support_access_request WHERE id = $1"
	assert.Equal(t, 1, d.countInOrg(t, a.ID, a.Owner, count, ofA))
	assert.Zero(t, d.countInOrg(t, a.ID, a.Owner, count, ofB))
	assert.Zero(t, one[int](t, d.login, count, ofA), "without an organization")

	const all = "SELECT string_agg(r::text, ',' ORDER BY id) FROM support_access_request r"
	before := one[string](t, sys, all)
	for _, sql := range []string{
		"UPDATE support_access_request SET started_at = now() - interval '2 days' WHERE id = $1",
		"UPDATE support_access_request SET emergency = false WHERE id = $1",
		"UPDATE support_access_request SET reason = 'another reason' WHERE id = $1",
		"UPDATE support_access_request SET requested_by = NULL, status = 'ended', started_at = now() WHERE id = $1",
		"DELETE FROM support_access_request WHERE id = $1",
		`INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
			SELECT org_id, requested_by, 'Sam', '', reason, role, duration, expires_at FROM support_access_request WHERE id = $1`,
	} {
		_, err := d.inOrg(t, a.ID, a.Owner, sql, ofA)
		assert.Equal(t, "42501", sqlState(err), sql)
	}
	assert.Equal(t, before, one[string](t, sys, all))
	_, err := sys.Exec(t.Context(), "UPDATE support_access_request SET reason = 'another reason' WHERE id = $1", ofA)
	require.NoError(t, err, "control: werbot_system writes")
}

// TestSupportForeignKeyIndexes: the purge deletes the requests of an organization and
// the accounts of its members. The foreign keys find the membership of a request and
// the requests of an account by an index; the plans are those of the statements that
// the foreign keys run.
func TestSupportForeignKeyIndexes(t *testing.T) {
	pool := rowsPool(t, ownerDB(t))
	const id = "'01a2a315-7219-78b2-ab9c-6a6f6a317bf2'"
	for index, sql := range map[string]string{
		"membership_pkey":          "DELETE FROM ONLY membership WHERE " + id + " = support_request_id AND " + id + " = org_id AND " + id + " = user_id AND 'admin' = role",
		"support_access_requester": "UPDATE ONLY support_access_request SET requested_by = NULL WHERE " + id + " = requested_by",
	} {
		var plan string
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), "SET LOCAL enable_seqscan = off"); err != nil {
				return err
			}
			return tx.QueryRow(t.Context(), "EXPLAIN (FORMAT JSON) "+sql).Scan(&plan)
		}))
		assert.Contains(t, plan, `"Index Name": "`+index+`"`)
		assert.Contains(t, plan, `"Index Cond"`)
	}
}

// TestSupportAccessOverAndReference: the end at the commit and the check of
// membership_support_request_fk, which is deferred too, meet in one commit, in either
// order: an account or an organization goes with an access that goes on, or an access
// begins in the transaction that takes the right to it.
func TestSupportAccessOverAndReference(t *testing.T) {
	const (
		end   = `WITH m AS (DELETE FROM membership WHERE support_request_id = @request) UPDATE support_access_request SET status = 'ended' WHERE id = @request`
		grant = `WITH r AS (UPDATE support_access_request SET status = 'active', started_at = now(), expires_at = now() + duration WHERE id = @request RETURNING *)
			INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id) SELECT org_id, requested_by, role, expires_at, id FROM r`
		disable = "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = @home AND user_id = @person"
		remove  = "DELETE FROM membership WHERE org_id = @home AND user_id = @person"
		noUser  = "DELETE FROM users WHERE id = @person"
		noOrg   = "DELETE FROM organization WHERE id = @org"
	)
	s := newOverStand(t)
	for name, c := range map[string]struct {
		statements []string
		want       string
	}{
		"account, home first":        {[]string{remove, end, noUser}, "gone"},
		"account, access first":      {[]string{end, remove, noUser}, "gone"},
		"organization, home first":   {[]string{disable, noOrg}, "gone"},
		"organization, access first": {[]string{noOrg, disable}, "gone"},
		"grant, home first":          {[]string{disable, grant}, "requester_disabled"},
		"grant, access first":        {[]string{grant, disable}, "requester_disabled"},
	} {
		t.Run(name, func(t *testing.T) {
			org := dbtest.NewTenant(t, s.login, "c")
			user, request := dbtest.NewSupport(t, s.login, org)
			s.member(t, s.home, user)
			if c.want == "gone" {
				dbtest.GrantSupport(t, s.login, request)
			}
			require.NoError(t, pgx.BeginFunc(t.Context(), s.sys, func(tx pgx.Tx) error {
				for _, sql := range c.statements {
					tag, err := tx.Exec(t.Context(), sql, pgx.NamedArgs{"request": request, "home": s.home, "person": user, "org": org.ID})
					if err != nil {
						return err
					}
					assert.EqualValues(t, 1, tag.RowsAffected(), "control: %s", sql)
				}
				return nil
			}))
			assert.Equal(t, c.want, one[string](t, s.sys, `SELECT coalesce((SELECT disabled_reason FROM membership WHERE support_request_id = $1 AND expires_at <= now()),
				CASE WHEN EXISTS (SELECT 1 FROM membership WHERE support_request_id = $1) THEN 'open' ELSE 'gone' END)`, request))
		})
	}
}
