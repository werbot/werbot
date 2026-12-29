package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const setParent = "UPDATE organization SET parent_id = $2 WHERE id = $1"

// orgSchema50 counts what 00920 adds: three columns, an index, two triggers and a function.
const orgSchema50 = `SELECT (SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND (table_name, column_name) IN
		(('organization', 'parent_id'), ('org_setting', 'msp_access'), ('support_access_request', 'msp_name')))
	+ (SELECT count(*) FROM pg_class WHERE relname = 'organization_parent_idx')
	+ (SELECT count(*) FROM pg_trigger WHERE tgname IN ('organization_parent_check', 'membership_support_demoted'))
	+ (SELECT count(*) FROM pg_proc WHERE proname = 'werbot_org_parent_check')`

// TestMigrationOrgParent: every organization is without a parent and lets nobody of
// one in without an owner after the upgrade. The hierarchy has one level, a child
// keeps its parent, and a parent goes after its children. Down refuses while there
// is a child and changes nothing then. B and its child stay as they are.
func TestMigrationOrgParent(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 900)
	require.NoError(t, err, "no child")
	require.Zero(t, count22(t, owner, orgSchema50))
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	_, err = sys.Exec(t.Context(), "INSERT INTO org_setting (org_id) SELECT id FROM organization ON CONFLICT DO NOTHING")
	require.NoError(t, err)
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	require.Equal(t, 7, count22(t, owner, orgSchema50))
	assert.Zero(t, count22(t, sys, "SELECT count(*) FROM organization WHERE parent_id IS NOT NULL"))
	assert.Equal(t, 2, count22(t, sys, "SELECT count(*) FROM org_setting WHERE msp_access = 'approval'"))

	run := func(sql string, args ...any) string {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		return sqlState(err)
	}
	child := func(parent uuid.UUID) (id uuid.UUID, state string) {
		t.Helper()
		err := sys.QueryRow(t.Context(), "INSERT INTO organization (name, parent_id) VALUES ('child', $1) RETURNING id", parent).Scan(&id)
		return id, sqlState(err)
	}
	ofA, state := child(a)
	require.Empty(t, state)
	ofB, state := child(b)
	require.Empty(t, state)
	hierarchy := func() string {
		t.Helper()
		return one[string](t, sys, "SELECT string_agg(concat_ws(' ', id, parent_id), ',' ORDER BY id) FROM organization")
	}
	before := hierarchy()

	_, state = child(ofA)
	assert.Equal(t, "23514", state, "a child of a child")
	_, state = child(uuid.New())
	assert.Equal(t, "23514", state, "a parent that is not there")
	lone := dbtest.Org(t, sys)
	assert.Equal(t, "23514", run(setParent, lone, lone), "its own parent")
	assert.Equal(t, "23514", run(setParent, a, lone), "a parent below another one")
	assert.Equal(t, "23514", run(setParent, ofA, lone), "another parent")
	assert.Equal(t, "23514", run(setParent, ofA, nil), "no parent any more")
	assert.Empty(t, run(setParent, ofA, a), "the same parent")
	assert.Empty(t, run("UPDATE organization SET name = 'renamed' WHERE id = $1", ofA))
	assert.Equal(t, "23001", run("DELETE FROM organization WHERE id = $1", a), "a parent with a child")
	assert.Equal(t, "23514", run("UPDATE org_setting SET msp_access = 'x' WHERE org_id = $1", a))
	assert.Empty(t, run("UPDATE org_setting SET msp_access = 'standing' WHERE org_id = $1", a))
	require.Empty(t, run("DELETE FROM organization WHERE id = $1", lone))
	assert.Equal(t, before, hierarchy())

	_, err = pr.DownTo(t.Context(), 900)
	require.ErrorContains(t, err, "organizations with a parent exist")
	assert.Equal(t, 7, count22(t, owner, orgSchema50), "nothing changed")
	assert.Equal(t, before, hierarchy())

	assert.Empty(t, run("DELETE FROM organization WHERE id = $1", ofA))
	assert.Empty(t, run("DELETE FROM organization WHERE id = $1", a), "a parent whose child is gone")
	assert.Equal(t, 2, count22(t, sys, "SELECT count(*) FROM organization"), "B and its child")
	assert.Empty(t, run("DELETE FROM organization WHERE id = $1", ofB))
	_, err = pr.DownTo(t.Context(), 900)
	require.NoError(t, err)
	assert.Zero(t, count22(t, owner, orgSchema50))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 7, count22(t, owner, orgSchema50))
}

// TestOrgParentForEveryRole: an organization gives itself no parent and no other one,
// and neither it nor the owner of the tables takes a child away from its parent.
func TestOrgParentForEveryRole(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.NewTenant(t, d.login, "a"), dbtest.NewTenant(t, d.login, "b")
	ofA, ofB := dbtest.NewChildTenant(t, d.login, a.ID, "of-a"), dbtest.NewChildTenant(t, d.login, b.ID, "of-b")
	parent := func(org uuid.UUID) *uuid.UUID {
		t.Helper()
		return one[*uuid.UUID](t, sys, "SELECT parent_id FROM organization WHERE id = $1", org)
	}
	for name, c := range map[string]struct {
		org uuid.UUID
		to  any
	}{
		"a root below another one": {dbtest.Org(t, sys), a.ID},
		"a child to another one":   {ofA.ID, b.ID},
		"a child to none":          {ofA.ID, nil},
	} {
		was := parent(c.org)
		n, err := d.inOrg(t, c.org, uuid.Nil, "UPDATE organization SET name = name WHERE id = $1", c.org)
		require.NoError(t, err)
		require.EqualValues(t, 1, n, "control: its own row")
		_, err = d.inOrg(t, c.org, uuid.Nil, setParent, c.org, c.to)
		assert.Equal(t, "23514", sqlState(err), name)
		assert.Equal(t, was, parent(c.org), name)
	}
	n, err := d.inOrg(t, b.ID, uuid.Nil, setParent, ofA.ID, nil)
	require.NoError(t, err)
	assert.Zero(t, n, "B sees no child of A")
	d.ddl(t, "ALTER TABLE organization NO FORCE ROW LEVEL SECURITY")
	assert.Equal(t, "23514", sqlState(d.as(t, db.RoleOwner, setParent, ofA.ID, nil)), "the owner of the tables")
	assert.Equal(t, []*uuid.UUID{&a.ID, &b.ID}, []*uuid.UUID{parent(ofA.ID), parent(ofB.ID)})
}

// TestOrgParentTwoAtOnce: "C under A" and "A under B" in two transactions that
// overlap make no second level, in either order: the later one waits and is refused.
func TestOrgParentTwoAtOnce(t *testing.T) {
	d := newRLSDB(t)
	sys, login := dbtest.SystemPool(t, d.login), dbtest.LoginPool(t, d.login)
	for name, childFirst := range map[string]bool{"C under A first": true, "A under B first": false} {
		t.Run(name, func(t *testing.T) {
			a, b, c := dbtest.Org(t, sys), dbtest.Org(t, sys), dbtest.Org(t, sys)
			first, second := []any{c, a}, []any{a, b}
			if !childFirst {
				first, second = second, first
			}
			tx, err := sys.Begin(t.Context())
			require.NoError(t, err)
			defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
			_, err = tx.Exec(t.Context(), setParent, first...)
			require.NoError(t, err)
			done := make(chan error, 1)
			go func() {
				_, err := sys.Exec(context.Background(), setParent, second...)
				done <- err
			}()
			require.Eventually(t, func() bool {
				return one[int](t, login, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 1
			}, 20*time.Second, 5*time.Millisecond, "it waits")
			require.NoError(t, tx.Commit(t.Context()))
			assert.Equal(t, "23514", sqlState(<-done))
			assert.Equal(t, 1, one[int](t, sys, "SELECT count(*) FROM organization WHERE id = ANY ($1) AND parent_id IS NOT NULL", []uuid.UUID{a, b, c}))
			assert.Zero(t, one[int](t, sys, "SELECT count(*) FROM organization c JOIN organization p ON p.id = c.parent_id WHERE p.parent_id IS NOT NULL"))
		})
	}
}

// TestSupportAccessNameOfParent: a request is support of the installation unless it
// names the parent, and the name is as long as that of an organization at most.
func TestSupportAccessNameOfParent(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a := dbtest.NewTenant(t, d.login, "a")
	for name, c := range map[string]struct {
		set   map[string]string
		state string
		want  int
	}{
		"no name":   {nil, "", 0},
		"longest":   {map[string]string{"msp_name": "repeat('ä', 128)"}, "", 128},
		"too long":  {map[string]string{"msp_name": "repeat('a', 129)"}, "23514", 0},
		"undecided": {map[string]string{"msp_name": "NULL"}, "23502", 0},
	} {
		id, state := insertSupport(t, sys, a.ID, dbtest.User(t, sys, a.ID, "member"), c.set)
		require.Equal(t, c.state, state, name)
		if state == "" {
			assert.Equal(t, c.want, one[int](t, sys, "SELECT length(msp_name) FROM support_access_request WHERE id = $1", id), name)
		}
	}
}
