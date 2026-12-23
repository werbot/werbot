package limits

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestSupportMemberTakesNoPlace: with a limit of four, the three new members of a
// tenant and a temporary one of support leave a place; a fourth member takes it.
func TestSupportMemberTakesNoPlace(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveHumans
	now := time.Now()
	for _, tn := range []dbtest.Tenant{e.a, e.b} {
		e.limit(tn.ID, l, 4)
		_, request := dbtest.NewSupport(t, e.pool, tn)
		dbtest.GrantSupport(t, e.pool, request)
	}
	require.NoError(t, e.checkAt(t, now, e.a.ID, l, uuid.Nil))

	e.member(t, e.a.ID, now)
	assertReached(t, e.checkAt(t, now, e.a.ID, l, uuid.Nil), l)
	require.NoError(t, e.checkAt(t, now, e.b.ID, l, uuid.Nil), "B has a place left")
}
