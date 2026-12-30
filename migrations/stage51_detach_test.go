package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// setParentNaming is setParent in a transaction whose werbot.detach_org is $3.
const setParentNaming = setParent + " AND set_config('werbot.detach_org', $3, true) = $3"

// TestMigrationOrgDetach: a child loses its parent only to werbot_system, in a transaction
// that names this child in werbot.detach_org, and never gets another one that way. Down
// brings the refusal for everybody back. The child of B stays its child.
func TestMigrationOrgDetach(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	d.ddl(t, "ALTER TABLE organization NO FORCE ROW LEVEL SECURITY") // the owner sees the rows
	a, b := dbtest.NewTenant(t, d.login, "a"), dbtest.NewTenant(t, d.login, "b")
	ofA, ofB := dbtest.NewChildTenant(t, d.login, a.ID, "of-a"), dbtest.NewChildTenant(t, d.login, b.ID, "of-b")
	parent := func(org uuid.UUID) *uuid.UUID {
		t.Helper()
		return one[*uuid.UUID](t, sys, "SELECT parent_id FROM organization WHERE id = $1", org)
	}
	detach := func(role string, named string) string {
		t.Helper()
		return sqlState(d.as(t, role, setParentNaming, ofA.ID, nil, named))
	}
	refused := func(why string) {
		t.Helper()
		for _, named := range []string{"", "%", ofB.ID.String(), a.ID.String()} {
			assert.Equal(t, "23514", detach(db.RoleSystem, named), "%s: it names %q", why, named)
		}
		assert.Equal(t, "23514", sqlState(d.as(t, db.RoleSystem, setParent, ofA.ID, nil)), "%s: no setting", why)
		assert.Equal(t, "23514", detach(db.RoleOwner, ofA.ID.String()), "%s: the owner of the tables", why)
		_, err := d.inOrg(t, ofA.ID, uuid.Nil, setParentNaming, ofA.ID, nil, ofA.ID.String())
		assert.Equal(t, "23514", sqlState(err), "%s: the organization itself", why)
		assert.Equal(t, "23514", sqlState(d.as(t, db.RoleSystem, setParentNaming, ofA.ID, b.ID, ofA.ID.String())), "%s: another parent", why)
		assert.Equal(t, &a.ID, parent(ofA.ID), why)
	}
	refused("up")
	_, err := pr.DownTo(t.Context(), 940)
	require.NoError(t, err)
	refused("down")
	assert.Equal(t, "23514", detach(db.RoleSystem, ofA.ID.String()), "down: nobody")
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	refused("up again")

	require.Empty(t, detach(db.RoleSystem, ofA.ID.String()))
	assert.Nil(t, parent(ofA.ID))
	assert.Equal(t, "23514", sqlState(d.as(t, db.RoleSystem, setParent, ofB.ID, nil)), "the setting went with its transaction")
	assert.Equal(t, &b.ID, parent(ofB.ID))
	assert.Empty(t, sqlState(d.as(t, db.RoleSystem, setParent, ofA.ID, b.ID)), "without a parent it can get one")
}
