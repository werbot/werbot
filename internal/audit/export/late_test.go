package export

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestMarkLate(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	maxAge := 18 * time.Hour
	edge, late, fresh := now.Add(-maxAge), now.Add(-maxAge-time.Nanosecond), now.Add(-time.Hour)
	recs := []Record{{ID: uuid.New(), Time: edge, Body: []byte("a")}, {ID: uuid.New(), Time: late, Body: []byte("b")},
		{ID: uuid.New(), Time: fresh, Body: []byte("c")}}

	assert.Equal(t, 1, markLate(recs, maxAge, 0, now))
	assert.False(t, recs[0].Late, "an event exactly maxAge old is on time")
	assert.Equal(t, edge, recs[0].Time)
	assert.True(t, recs[1].Late, "maxAge + 1 ns is late")
	assert.Equal(t, now, recs[1].Time, "a late event goes with the delivery time")
	assert.Equal(t, late, recs[1].OriginalTime)
	assert.Equal(t, []byte("b"), recs[1].Body, "the body is never changed")
	assert.False(t, recs[2].Late)
	assert.Zero(t, recs[2].OriginalTime)

	old := []Record{{ID: uuid.New(), Time: now.AddDate(0, 0, -30)}}
	assert.Zero(t, markLate(old, 0, time.Minute, now), "maxAge 0: no window")
	assert.False(t, old[0].Late)
	assert.Equal(t, now.AddDate(0, 0, -30), old[0].Time)

	inside := []Record{{ID: uuid.New(), Time: now.Add(-maxAge + time.Minute)}}
	assert.Equal(t, 1, markLate(inside, maxAge, 2*time.Minute, now), "the margin counts the delivery still to come")
	assert.Equal(t, now, inside[0].Time, "the late time is the delivery start, not now + margin")
}
