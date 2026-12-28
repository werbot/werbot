package gateway

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// holds adds n connections of person, all charged with about kib KiB of input that nobody read. The
// input is that of one session, another one on the connection is idle.
func holds(b *windowBudget, person uuid.UUID, n int, kib int64) (idle *windowChannel) {
	for range n {
		cw := &connWindow{}
		newWindowChannel(nil, cw, b, person).slotted.Store(true)
		cw.wireIn.Store((kib << 10) * windowKDen / windowKNum)
		idle = newWindowChannel(nil, cw, b, person)
		idle.slotted.Store(true)
	}
	return idle
}

// lost runs a pass and returns how many channels each person lost, and the owners in order. The
// input still waits: nothing drains it.
func lost(t *testing.T, b *windowBudget) (count map[uuid.UUID]int, owners []uuid.UUID) {
	t.Helper()
	require.Greater(t, b.total(), b.limit, "the budget is over its limit")
	channels, conns := b.recomputeAndEvict(time.Unix(1, 0)) // the same time for all: nothing drains too long
	require.Empty(t, conns)
	require.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen)
	count = map[uuid.UUID]int{}
	for _, ch := range channels {
		count[ch.drainPerson]++
		owners = append(owners, ch.drainPerson)
	}
	return count, owners
}

// liveShare is what person holds without what still drains.
func liveShare(b *windowBudget, person uuid.UUID) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	perPerson, _, _ := b.hotLocked()
	return perPerson[person] - b.drainingBy[person]
}

// Two people are over a quarter of the budget. The one with the smaller share has the bigger
// channels and loses none as long as the other one holds more, also in the passes that follow.
func TestPassTakesFromTheLargestShare(t *testing.T) {
	b, large, small := newTestBudget(256<<20), uuid.New(), uuid.New()
	holds(b, small, 20, 3300) // 64.8 MiB
	for range 5 {
		holds(b, large, 100, 1980) // 195 MiB more: whoever loses channels comes back
		count, _ := lost(t, b)
		assert.Zero(t, count[small])
		assert.Positive(t, count[large])
	}
}

// What the largest holder lost may still drain. It counts, so that this person does not look
// small beside somebody who lost nothing.
func TestPassCountsWhatStillDrains(t *testing.T) {
	b, large, small := newTestBudget(128<<20), uuid.New(), uuid.New()
	holds(b, small, 20, 2<<10)  // 40 MiB
	holds(b, large, 200, 1<<10) // 200 MiB
	count, _ := lost(t, b)
	assert.Zero(t, count[small])

	holds(b, small, 10, 5<<10) // 90 MiB, more than the other one has beside what drains
	holds(b, large, 10, 1<<10)
	require.Greater(t, liveShare(b, small), liveShare(b, large))
	count, _ = lost(t, b)
	assert.Zero(t, count[small])
}

// A pass counts again after each channel: the larger share loses until both are alike, then both
// lose, whoever has the bigger channels.
func TestPassTakesUntilSharesAreAlike(t *testing.T) {
	b, larger, smaller := newTestBudget(128<<20), uuid.New(), uuid.New()
	holds(b, larger, 45, 2<<10)  // 90 MiB
	holds(b, smaller, 60, 1<<10) // 60 MiB
	count, _ := lost(t, b)
	assert.Positive(t, count[smaller])
	assert.InDelta(t, liveShare(b, larger), liveShare(b, smaller), 3<<20)
}

// Equal shares lose in turn, and in the same order each time.
func TestPassTakesFromEqualSharesInTurn(t *testing.T) {
	b, first, second := newTestBudget(128<<20), uuid.New(), uuid.New()
	for range 40 {
		holds(b, first, 1, 2<<10)
		holds(b, second, 1, 2<<10)
	}
	_, owners := lost(t, b)
	require.Greater(t, len(owners), 20)
	require.Less(t, len(owners), 40, "both keep some")
	for i, person := range owners {
		assert.Equal(t, []uuid.UUID{first, second}[i%2], person, "channel %d", i)
	}
}

// One person is over a quarter: twenty small holders beside lose nothing, whatever the size of
// their channels.
func TestPassSparesSmallHolders(t *testing.T) {
	b, large := newTestBudget(128<<20), uuid.New()
	for range 20 {
		holds(b, uuid.New(), 1, 4<<10)
	}
	holds(b, large, 64, 1<<10)
	count, _ := lost(t, b)
	assert.Len(t, count, 1)
	assert.Positive(t, count[large])
}

// Nobody is over a quarter: the biggest channels go first, whatever their owner has besides.
func TestPassWithoutLargeShareTakesTheBiggest(t *testing.T) {
	b, many := newTestBudget(128<<20), uuid.New()
	holds(b, many, 10, 3<<10) // the largest share, 30 MiB
	var big []uuid.UUID
	for range 5 {
		big = append(big, uuid.New())
		holds(b, big[len(big)-1], 1, 24<<10)
	}
	_, owners := lost(t, b)
	assert.Equal(t, big[:2], owners)
}

// The largest share may have nothing to give, only what drains and an idle session. Then the next
// one loses, and the pass gets to its end.
func TestPassSkipsAShareWithNothingToTake(t *testing.T) {
	b, drains, holder := newTestBudget(128<<20), uuid.New(), uuid.New()
	idle := holds(b, drains, 1, 0)
	b.draining.Store(500 << 20)
	b.drainingBy[drains] = 500 << 20
	holds(b, holder, 70, 2<<10)
	count, _ := lost(t, b)
	assert.Len(t, count, 1)
	assert.Positive(t, count[holder])
	assert.Len(t, b.conns[idle.cw].channels, 2)
}

// logins adds n connections of person without a session that sent wire bytes.
func logins(b *windowBudget, person uuid.UUID, n int, wire int64) {
	for range n {
		cw := &connWindow{conn: &fakeCloser{}}
		cw.wireIn.Store(wire)
		b.registerConn(cw, person)
	}
}

// The same for connections without a session: the one who holds most in many small ones loses them
// before somebody with fewer bigger ones, until both are alike.
func TestPassClosesConnectionsOfTheLargestShare(t *testing.T) {
	for name, tc := range map[string]struct {
		small int
		alike bool
	}{"stays larger": {100, false}, "until alike": {200, true}} { // 34.8 and 69.5 MiB
		t.Run(name, func(t *testing.T) {
			b, large, small := newTestBudget(128<<20), uuid.New(), uuid.New()
			b.recomputing.Store(true) // no pass before all are there
			logins(b, small, tc.small, windowConnWireCap)
			logins(b, large, 1000, 0) // 97.7 MiB
			require.Greater(t, b.total(), b.limit)
			channels, closed := b.recomputeAndEvict(time.Now())
			assert.Empty(t, channels)
			require.NotEmpty(t, closed)
			if tc.alike {
				assert.Less(t, len(b.connsOf(small)), tc.small)
				assert.InDelta(t, liveShare(b, large), liveShare(b, small), 1<<20)
			} else {
				assert.Len(t, b.connsOf(small), tc.small)
			}
		})
	}
}

// The people of a pass stay those over a quarter at its start: one whose channels were not enough
// loses connections without a session too, though less than a quarter is left by then.
func TestPassGoesOnWithThePeopleOfItsStart(t *testing.T) {
	b, large := newTestBudget(128<<20), uuid.New()
	b.recomputing.Store(true) // no pass before all are there
	for range 5 {
		holds(b, uuid.New(), 1, 21<<10) // 105 MiB
	}
	holds(b, large, 10, 1<<10) // 10 MiB
	logins(b, large, 250, 0)   // 24 MiB
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Len(t, channels, 10)
	assert.NotEmpty(t, conns)
	assert.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen)
}
