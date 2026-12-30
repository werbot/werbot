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

// So many people that nobody is over a quarter: whoever holds most loses first here too. Those who
// fill up again after each pass take nothing from the one with less, though those channels are the
// oldest and as full.
func TestPassWithoutLargeShareTakesFromTheLargest(t *testing.T) {
	b, less := newTestBudget(128<<20), uuid.New()
	b.recomputing.Store(true) // no pass before all are there
	holds(b, less, 9, 2<<10)  // 18 MiB, an equal share of what a pass leaves is 21.8
	others := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	for range 5 {
		for _, person := range others {
			for liveShare(b, person) < 30<<20 {
				holds(b, person, 1, 2<<10)
			}
		}
		_, _, anyHot := b.hotLocked()
		require.False(t, anyHot)
		count, _ := lost(t, b)
		assert.Zero(t, count[less])
		assert.Len(t, count, len(others))
		for ch := range b.shed {
			b.releaseDrain(ch) // it is empty at once
		}
	}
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
	logins(b, large, 1, windowConnWireCap)
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Len(t, channels, 10)
	assert.NotEmpty(t, conns)
	assert.EqualValues(t, windowConnWireCap, conns[0].wireIn.Load(), "the biggest one goes first")
	assert.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen)
}

// Channels and connections are one order: whoever holds most in connections without a session
// loses the channels, then these connections, before somebody with less loses a channel. A
// connection with a session stays.
func TestPassClosesConnectionsBeforeOthersLoseChannels(t *testing.T) {
	b, idle, uploads := newTestBudget(256<<20), uuid.New(), uuid.New()
	b.recomputing.Store(true)                             // no pass before all are there
	holds(b, uploads, 25, 3<<10)                          // 75 MiB
	session := holds(b, idle, 1, 0)                       // an idle one
	holds(b, idle, 10, 1<<10)                             // 10 MiB
	last := newWindowChannel(nil, &connWindow{}, b, idle) // the only one of a connection that is closed already
	last.slotted.Store(true)
	last.cw.wireIn.Store(1 << 20)
	logins(b, idle, 1000, windowConnWireCap) // 348 MiB
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Len(t, channels, 11)
	for _, ch := range channels {
		assert.Equal(t, idle, ch.drainPerson)
	}
	assert.Greater(t, len(conns), 500)
	assert.NotContains(t, conns, last.cw)
	assert.Len(t, b.connsOf(uploads), 25)
	assert.Contains(t, b.conns, session.cw)
	assert.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen)
}

// terminals adds n connections of person with one session each that holds wire bytes of input.
func terminals(b *windowBudget, person uuid.UUID, n int, wire int64) {
	for range n {
		cw := &connWindow{conn: &fakeCloser{}}
		b.registerConn(cw, person)
		newWindowChannel(nil, cw, b, person).slotted.Store(true)
		cw.wireIn.Store(wire)
	}
}

// What a person lost still drains and counts, so that this person holds most with only terminals
// and idle streams left. They would give back next to nothing: they stay, and the others lose.
func TestPassKeepsWhatHoldsNextToNothing(t *testing.T) {
	b, drains := newTestBudget(128<<20), uuid.New()
	b.recomputing.Store(true)                 // no pass before all are there
	terminals(b, drains, 5, 36)               // a keystroke
	terminals(b, drains, 5, windowStuckMin/2) // a pasted text
	for cw := range b.conns {
		newWindowChannel(nil, cw, b, drains) // an idle stream
	}
	b.draining.Store(28 << 20)
	b.drainingBy[drains] = 28 << 20
	for range 5 {
		holds(b, uuid.New(), 9, 3<<10) // 27.4 MiB
	}
	_, _, anyHot := b.hotLocked()
	require.False(t, anyHot)
	count, _ := lost(t, b)
	assert.Zero(t, count[drains])
	assert.Len(t, count, 5)
	for _, cw := range b.connsOf(drains) {
		assert.Len(t, b.conns[cw].channels, 2)
	}
}

// Very many small channels are together no little, and are taken. Those that are left hold an
// eighth of the budget at most, whatever they are, and the pass gets to its end.
func TestPassLeavesAnEighthInSmallChannels(t *testing.T) {
	const limit = 128 << 20
	for name, tc := range map[string]struct {
		conns, streams int
		wire           int64
		taken          bool
	}{
		"sessions":      {1500, 0, 32 << 10, true},
		"idle sessions": {4500, 0, 100, false},
		"streams":       {20, 400, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			b, many, uploads := newTestBudget(limit), uuid.New(), uuid.New()
			b.recomputing.Store(true) // no pass before all are there
			terminals(b, many, tc.conns, tc.wire)
			for cw := range b.conns {
				for range tc.streams {
					newWindowChannel(nil, cw, b, many)
				}
			}
			holds(b, uploads, 14, 3<<10) // 42 MiB
			require.Greater(t, b.total(), b.limit)
			channels, _ := b.recomputeAndEvict(time.Now())
			require.NotEmpty(t, channels)
			assert.Equal(t, tc.taken, channels[0].drainPerson == many)
			assert.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen)
			if !tc.taken {
				var left int64
				for _, cw := range b.connsOf(many) {
					left += b.conns[cw].held()
				}
				assert.LessOrEqual(t, left, int64(limit/8))
			}
		})
	}
}

// Channels of a connection share its unread input. What this pass took with one of them is not
// taken off once more with the connection, though an ended channel is left on it.
func TestPassCountsInputOfAConnectionOnce(t *testing.T) {
	b, large, small := newTestBudget(128<<20), uuid.New(), uuid.New()
	b.recomputing.Store(true)                // no pass before all are there
	logins(b, large, 300, windowConnWireCap) // 104 MiB
	for range 20 {
		cw := &connWindow{conn: &fakeCloser{}}
		b.registerConn(cw, large)
		newWindowChannel(nil, cw, b, large)
		newWindowChannel(nil, cw, b, large).charge.Store(windowEndedChannel)
		cw.ended.Add(windowEndedChannel)
		cw.wireIn.Store(512 << 10)
	}
	holds(b, small, 10, 3<<10) // 30 MiB
	channels, conns := b.recomputeAndEvict(time.Now())
	assert.Len(t, channels, 20)
	assert.NotEmpty(t, conns)
	assert.Len(t, b.connsOf(small), 10)
	assert.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen)
}
