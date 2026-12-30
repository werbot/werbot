package limits

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// TestCheckChildOrganizations: every child takes a place, whatever its state. The parent
// is asked as werbot_system: its own transaction does not see its children.
func TestCheckChildOrganizations(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitChildOrganizations
	check := func(orgID uuid.UUID) error {
		org := e.svc.For(t.Context(), orgID)
		return dbx.System(t.Context(), e.pool, dbx.ReasonLogin, func(tx pgx.Tx) error { return org.Check(t.Context(), tx, l) })
	}
	e.limit(e.a.ID, l, 4)
	e.limit(e.b.ID, l, 4)
	child := func(parent uuid.UUID, set string) {
		t.Helper()
		e.exec(t, "UPDATE organization SET "+set+" WHERE id = $1", dbtest.NewChildTenant(t, e.pool, parent, "x").ID)
	}
	require.NoError(t, check(e.a.ID), "no child")
	child(e.a.ID, "state = 'active'")
	child(e.a.ID, "state = 'suspended'")
	child(e.a.ID, "state = 'pending_deletion', purge_after = now() + interval '30 days'")
	child(e.b.ID, "state = 'active'")
	require.NoError(t, check(e.a.ID), "3 places taken")
	child(e.a.ID, "state = 'pending_deletion', purge_after = now(), purge_started_at = now()")
	assertReached(t, check(e.a.ID), l)
	require.NoError(t, check(e.b.ID), "B has places left")
	e.noLimit(e.a.ID)
	require.NoError(t, check(e.a.ID), "a plan without the limit")
}
