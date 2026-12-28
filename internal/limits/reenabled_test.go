package limits

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// TestCountHumansReenabled: a member enabled again in the window takes a place
// as a new member does; one disabled again does not.
func TestCountHumansReenabled(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveHumans
	long := noon.Add(-31 * day)
	enable := func(user uuid.UUID, at time.Time) {
		e.exec(t, "UPDATE membership SET enabled_at = $2 WHERE user_id = $1", user, at)
	}
	e.limit(e.a.ID, l, 2)
	e.limit(e.b.ID, l, 2)
	e.member(t, e.b.ID, noon.Add(-day))
	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil), "B: 1 place taken")

	e.active(t, e.a.ID, "human", uuid.New(), 1)
	e.member(t, e.a.ID, long) // never enabled again
	back := e.member(t, e.a.ID, long)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "1 place taken")

	enable(back, long)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "enabled again before the window")
	enable(back, noon.Add(-day))
	assertReached(t, e.check(t, e.a.ID, l, uuid.Nil), l)
	assertReached(t, e.check(t, e.a.ID, l, back), l) // not active yet

	e.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1", back)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "disabled takes none")

	require.NoError(t, e.check(t, e.b.ID, l, uuid.Nil))
	e.limit(e.b.ID, l, 1)
	assertReached(t, e.check(t, e.b.ID, l, uuid.Nil), l) // still 1
}
