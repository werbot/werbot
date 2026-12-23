package migrations_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// supportRequest is a valid request; each test changes some of its columns.
var supportRequest = map[string]string{"requester_name": "'Sam'", "requester_email": "'sam@support.example.test'", "reason": "'ten chars.'",
	"role": "'member'", "duration": "'1 hour'", "expires_at": "now() + interval '12 hours'"}

// insertSupport inserts supportRequest with the changes of set, SQL by column, and
// returns the id and the SQLSTATE of a refusal.
func insertSupport(t *testing.T, sys *pgxpool.Pool, org, user uuid.UUID, set map[string]string) (id uuid.UUID, state string) {
	t.Helper()
	columns, values := []string{"org_id", "requested_by"}, []string{"$1", "$2"}
	for name, value := range supportRequest {
		if changed, ok := set[name]; ok {
			value = changed
		}
		columns, values = append(columns, name), append(values, value)
	}
	for name, value := range set {
		if _, ok := supportRequest[name]; !ok {
			columns, values = append(columns, name), append(values, value)
		}
	}
	err := sys.QueryRow(t.Context(), fmt.Sprintf("INSERT INTO support_access_request (%s) VALUES (%s) RETURNING id",
		strings.Join(columns, ", "), strings.Join(values, ", ")), org, user).Scan(&id)
	if state = sqlState(err); state == "" {
		require.NoError(t, err)
	}
	return id, state
}

// supportSchema counts what 00867 and 00868 add to other tables, and the table.
const supportSchema = `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND ((table_name, column_name) IN
	(('membership', 'expires_at'), ('membership', 'support_request_id'), ('org_setting', 'support_emergency_access'))
	OR (table_name, column_name) = ('support_access_request', 'id'))`

// TestMigrationSupportAccess: the migrations go on top of 00866, with rows and
// without, and leave every membership as it is. Down takes the temporary members
// away and nobody else, so that none of them stays for good.
func TestMigrationSupportAccess(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		t.Run(fmt.Sprintf("seeded %v", seeded), func(t *testing.T) {
			d := newRLSDB(t)
			sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
			pr := provider22(t, owner)
			_, err := pr.DownTo(t.Context(), 866)
			require.NoError(t, err)
			require.Zero(t, count22(t, owner, supportSchema))
			if seeded {
				dbtest.User(t, sys, dbtest.Org(t, sys), principal.RoleOwner)
			}
			const members = "SELECT coalesce(string_agg(concat_ws(' ', org_id, user_id, role, created_at), ','), '') FROM membership"
			before := one[string](t, sys, members)
			require.Equal(t, seeded, before != "", "control")
			_, err = pr.Up(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 4, count22(t, owner, supportSchema))
			assert.Equal(t, before, one[string](t, sys, members))
			assert.Zero(t, count22(t, sys, "SELECT count(*) FROM membership WHERE expires_at IS NOT NULL OR support_request_id IS NOT NULL"))
			assert.Zero(t, count22(t, sys, "SELECT count(*) FROM org_setting WHERE support_emergency_access <> 'allowed'"))

			a, b := dbtest.NewTenant(t, d.login, "a"), dbtest.NewTenant(t, d.login, "b")
			before = one[string](t, sys, members)
			requester, request := dbtest.NewSupport(t, d.login, a)
			dbtest.GrantSupport(t, d.login, request)
			dbtest.NewSupport(t, d.login, b) // pending
			former, done := dbtest.NewSupport(t, d.login, b)
			_, err = sys.Exec(t.Context(), "UPDATE support_access_request SET status = 'denied' WHERE id = $1", done)
			require.NoError(t, err)
			_, err = sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", former)
			require.NoError(t, err)
			// A database without the foreign key can have a member whose request is closed.
			_, stale := dbtest.NewSupport(t, d.login, b)
			dbtest.GrantSupport(t, d.login, stale)
			d.ddl(t, "ALTER TABLE membership DROP CONSTRAINT membership_support_request_fk")
			_, err = sys.Exec(t.Context(), "UPDATE support_access_request SET status = 'ended' WHERE id = $1", stale)
			require.NoError(t, err)
			// What a temporary member can leave behind goes with the membership.
			dbtest.Team(t, sys, a.ID, requester)
			_, err = sys.Exec(t.Context(), "INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES ('x', $1, $2, now() + interval '1 day')", requester, a.ID)
			require.NoError(t, err)
			require.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM membership WHERE user_id = $1", requester), "control")

			_, err = pr.DownTo(t.Context(), 866)
			require.NoError(t, err)
			assert.Zero(t, count22(t, owner, supportSchema))
			assert.Zero(t, one[int](t, sys, `SELECT (SELECT count(*) FROM membership WHERE user_id = $1) + (SELECT count(*) FROM user_session WHERE user_id = $1)
				+ (SELECT count(*) FROM team_member WHERE user_id = $1)`, requester), "the temporary member is gone")
			assert.Equal(t, before, one[string](t, sys, members), "every other member stays")
			assert.Zero(t, count22(t, owner, "SELECT count(*) FROM pg_proc WHERE proname LIKE '%support\\_%'"))

			_, err = pr.Up(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before, one[string](t, sys, members))
		})
	}
}

// TestSupportDownWaits: Down waits for an access that is about to begin, and takes its
// member away too.
func TestSupportDownWaits(t *testing.T) {
	d := newRLSDB(t)
	sys, login := dbtest.SystemPool(t, d.login), dbtest.LoginPool(t, d.login)
	pr := provider22(t, dbtest.OwnerPool(t, d.login))
	_, err := pr.DownTo(t.Context(), 867)
	require.NoError(t, err)
	a := dbtest.NewTenant(t, d.login, "a")
	user, request := dbtest.NewSupport(t, d.login, a)
	down := make(chan error, 1)
	require.NoError(t, pgx.BeginFunc(t.Context(), sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "UPDATE support_access_request SET status = 'active', started_at = now() WHERE id = $1", request); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO membership (org_id, user_id, role, expires_at, support_request_id)
			VALUES ($1, $2, 'admin', now() + interval '1 hour', $3)`, a.ID, user, request); err != nil {
			return err
		}
		go func() { _, err := pr.DownTo(t.Context(), 866); down <- err }()
		require.Eventually(t, func() bool {
			return one[int](t, login, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 1
		}, 20*time.Second, 20*time.Millisecond)
		return nil
	}))
	require.NoError(t, <-down)
	assert.Zero(t, one[int](t, sys, "SELECT count(*) FROM membership WHERE user_id = $1", user))
	assert.Equal(t, 3, one[int](t, sys, "SELECT count(*) FROM membership WHERE org_id = $1", a.ID))
}

// TestSupportRequestChecks: the limits of a request hold in the database, and one
// person has one open request in an organization.
func TestSupportRequestChecks(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	user := dbtest.User(t, sys, b, principal.RoleMember)
	closed := func(set map[string]string) map[string]string { set["status"] = "'denied'"; return set }
	for name, set := range map[string]map[string]string{
		"longest reason": {"reason": "repeat('я', 1000)"}, "longest ticket": {"ticket": "repeat('я', 256)"},
		"shortest": {"duration": "'15 minutes'"}, "longest": {"duration": "'4 hours'"}, "admin": {"role": "'admin'"},
		"longest emergency": {"emergency": "true", "duration": "'1 hour'"},
	} {
		_, state := insertSupport(t, sys, a, user, closed(set))
		assert.Empty(t, state, name)
	}
	for name, set := range map[string]map[string]string{
		"short reason": {"reason": "'nine char'"}, "long reason": {"reason": "repeat('a', 1001)"}, "long ticket": {"ticket": "repeat('a', 257)"},
		"too short": {"duration": "'14 minutes 59 seconds'"}, "too long": {"duration": "'4 hours 1 second'"}, "endless": {"duration": "'infinity'"},
		"long emergency": {"emergency": "true", "duration": "'1 hour 1 second'"}, "owner": {"role": "'owner'"},
	} {
		_, state := insertSupport(t, sys, a, user, closed(set))
		assert.Equal(t, "23514", state, name)
	}
	for _, status := range []string{"active", "ended", "revoked"} {
		_, state := insertSupport(t, sys, a, user, map[string]string{"status": "'" + status + "'"})
		assert.Equal(t, "23514", state, "%s without a start", status)
	}
	_, state := insertSupport(t, sys, a, user, map[string]string{"status": "'open'"})
	assert.Equal(t, "23514", state)

	first, state := insertSupport(t, sys, a, user, nil)
	require.Empty(t, state)
	_, state = insertSupport(t, sys, a, user, nil)
	assert.Equal(t, "23505", state, "pending")
	_, state = insertSupport(t, sys, b, user, nil)
	assert.Empty(t, state, "another organization")
	for status, want := range map[string]string{"active": "23505", "revoked": ""} {
		_, err := sys.Exec(t.Context(), "UPDATE support_access_request SET status = $2, started_at = now() WHERE id = $1", first, status)
		require.NoError(t, err)
		id, state := insertSupport(t, sys, a, user, nil)
		assert.Equal(t, want, state, status)
		_, err = sys.Exec(t.Context(), "DELETE FROM support_access_request WHERE id = $1", id)
		require.NoError(t, err)
	}

	_, err := sys.Exec(t.Context(), "UPDATE org_setting SET support_emergency_access = 'disabled' WHERE org_id = $1", a)
	require.NoError(t, err)
	_, err = sys.Exec(t.Context(), "UPDATE org_setting SET support_emergency_access = 'maybe' WHERE org_id = $1", a)
	assert.Equal(t, "23514", sqlState(err))
	assert.Equal(t, "allowed", one[string](t, sys, "SELECT support_emergency_access FROM org_setting WHERE org_id = $1", b))
}
