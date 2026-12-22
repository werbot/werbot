package limits

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// TestCheckOwnStorage: own_storage above 0, or no such limit, allows an own
// bucket; 0 and less refuse it, in the plan and in org_limit, for that
// organization alone. A limit that cannot be read is no refusal but an error.
func TestCheckOwnStorage(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitOwnStorage
	e.limit(e.b.ID, l, 1)
	e.noLimit(e.a.ID)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "no limit")
	for _, v := range []int64{0, -1} {
		e.limit(e.a.ID, l, v)
		err := e.check(t, e.a.ID, l, uuid.Nil)
		assertReached(t, err, l)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
		require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil))
	}
	e.limit(e.a.ID, l, 1)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil))
	none := int64(0)
	e.own(t, e.a.ID, l, &none)
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)

	org := e.svc.For(t.Context(), e.a.ID)
	err := e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return org.Check(t.Context(), failTx{tx, "GetOrgLimit"}, l) })
	require.ErrorIs(t, err, errTx)
	require.NotErrorIs(t, err, sdk.ErrLimitReached)
}
