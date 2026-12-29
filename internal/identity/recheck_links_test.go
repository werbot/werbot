package identity

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLinkCheckWithinAnHour: 1,000 people of a provider that needs 0.8 s for an answer and
// 1,000 of ten others are due at once. All are checked in the first run, and for five hours
// nobody waits longer than an hour and the time of a run for the next check.
func TestLinkCheckWithinAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		w.add(1000, time.Hour, 800*time.Millisecond)
		for range 10 {
			w.add(100, time.Hour, 300*time.Millisecond)
		}
		start := time.Now()
		for next := start; next.Before(start.Add(5 * time.Hour)); next = next.Add(testInterval) {
			time.Sleep(time.Until(next))
			_, err := w.run(t)
			require.NoError(t, err)
		}
		for _, l := range w.links {
			require.GreaterOrEqual(t, len(l.asked), 5, l.Subject)
			require.WithinRange(t, l.asked[0], start, start.Add(testTimeout))
			for i, at := range l.asked[1:] {
				require.LessOrEqual(t, at.Sub(l.asked[i]), time.Hour+testTimeout, l.Subject)
			}
		}
	})
}

// TestLinkCheckSlowProvider: a provider that needs 10 s for each answer has the oldest links.
// Those of three others are checked beside it, none of them waits for its time to end. What it
// did not get to is due in the next run.
func TestLinkCheckSlowProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		slow := w.add(300, 3*time.Hour, 10*time.Second)
		others := []uuid.UUID{w.add(100, 2*time.Hour, 0), w.add(100, 2*time.Hour, 100*time.Millisecond), w.add(100, 2*time.Hour, time.Second)}
		start := time.Now()
		took, err := w.run(t)
		require.NoError(t, err)
		for _, l := range w.links {
			if l.IDP != slow {
				require.Len(t, l.asked, 1)
				require.Less(t, l.asked[0].Sub(start), 30*time.Second)
			}
		}
		for _, idp := range others {
			assert.Zero(t, w.due(idp))
		}
		first := w.asked(slow)
		assert.InDelta(t, 100, first, 4, "4 calls at once, to the end")
		assert.Less(t, took, testTimeout)
		assert.Equal(t, 300-first, w.due(slow), "not asked, so not checked")

		time.Sleep(testInterval)
		_, err = w.run(t)
		require.NoError(t, err)
		assert.InDelta(t, 2*first, w.asked(slow), 8)
		for _, l := range w.links {
			assert.LessOrEqual(t, len(l.asked), 1, "the next run goes on with the others")
		}
	})
}

// TestLinkCheckManySlowProviders: slow providers with the oldest links could take all places.
// The links of the others have their turn all the same.
func TestLinkCheckManySlowProviders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		for range 4 {
			w.add(100, 3*time.Hour, 9*time.Second)
		}
		fast := w.add(500, 2*time.Hour, 300*time.Millisecond)
		start := time.Now()
		_, err := w.run(t)
		require.NoError(t, err)
		assert.Equal(t, 500, w.asked(fast))
		for _, l := range w.links[400:] {
			require.Less(t, l.asked[0].Sub(start), time.Minute)
		}
	})
}

// TestLinkCheckCallsAtOnce: a provider gets one call until it has answered, then at most 4 at
// the same time, all of them together 16.
func TestLinkCheckCallsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		alone := w.add(20, 2*time.Hour, time.Second)
		_, err := w.run(t)
		require.NoError(t, err)
		assert.Equal(t, 4, w.most[alone])
		assert.Equal(t, 4, w.mostAll)
		for _, l := range w.links[1:] {
			assert.GreaterOrEqual(t, l.asked[0].Sub(w.links[0].asked[0]), time.Second, "after the first answer")
		}

		for range 10 {
			w.add(20, 2*time.Hour, time.Second)
		}
		_, err = w.run(t)
		require.NoError(t, err)
		assert.Equal(t, 16, w.mostAll)
		for idp, most := range w.most {
			assert.LessOrEqual(t, most, 4)
			assert.Equal(t, 20, w.asked(idp))
		}
	})
}

// TestLinkCheckGivesAllBack: one provider has far more people than a run can ask about. All the
// others are due in the next run, those that waited longest first.
func TestLinkCheckGivesAllBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		idp := w.add(10_000, 2*time.Hour, 500*time.Millisecond)
		_, err := w.run(t)
		require.NoError(t, err)
		assert.InDelta(t, 2040, w.asked(idp), 10)
		assert.Equal(t, 10_000-w.asked(idp), w.due(idp))
	})
}

// TestLinkCheckErrors: a link whose answer a busy database did not take is asked for once in a
// run and is due in the next one. After another error it is not, and neither a panic nor an
// error holds up the other links.
func TestLinkCheckErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		idp := w.add(150, 2*time.Hour, 100*time.Millisecond)
		broken := errors.New("broken")
		w.fail[w.links[0].LinkID], w.fail[w.links[120].LinkID] = ErrNotSignedOut, ErrNotSignedOut
		w.fail[w.links[1].LinkID] = broken
		w.links[2].Subject = "panic"
		_, err := w.run(t)
		require.ErrorIs(t, err, ErrNotSignedOut)
		require.ErrorIs(t, err, broken)
		require.ErrorContains(t, err, "panic")
		assert.Equal(t, 150, w.asked(idp), "each link once")
		assert.Equal(t, 2, w.due(idp))

		time.Sleep(testInterval)
		w.fail = map[LinkID]error{}
		_, err = w.run(t)
		require.NoError(t, err)
		assert.Equal(t, 152, w.asked(idp))
		assert.Len(t, w.links[0].asked, 2)
		assert.Len(t, w.links[120].asked, 2)
		assert.Zero(t, w.due(idp))
	})
}

// TestLinkCheckNoAnswer: a provider that does not answer is asked once, one that stops to answer
// four times in a row. Only the links that it was asked about count as checked: the others are
// due in the next run.
func TestLinkCheckNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		down, limited := w.add(300, 2*time.Hour, time.Second), w.add(300, 2*time.Hour, time.Second)
		for i, l := range w.links {
			if l.IDP == down || i >= 350 || i%10 == 5 {
				w.fail[l.LinkID] = ErrNoAnswer
			}
		}
		_, err := w.run(t)
		require.NoError(t, err)
		assert.Equal(t, 1, w.asked(down))
		assert.Equal(t, 299, w.due(down))
		asked := w.asked(limited)
		assert.InDelta(t, 55, asked, 5, "four, but not in a row, do not count")
		assert.Equal(t, 300-asked, w.due(limited))

		time.Sleep(testInterval)
		w.fail = map[LinkID]error{}
		_, err = w.run(t)
		require.NoError(t, err)
		assert.Equal(t, 300, w.asked(down))
		assert.Zero(t, w.due(down)+w.due(limited))
	})
}

// TestLinkCheckStoreAway: the answers of a provider cannot be stored any more. It is left alone
// after four in a row, so few tokens get lost, and the others are due in the next run.
func TestLinkCheckStoreAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		idp, away := w.add(300, 2*time.Hour, time.Second), errors.New("the database is away")
		for _, l := range w.links[50:] {
			w.fail[l.LinkID] = away
		}
		_, err := w.run(t)
		require.ErrorIs(t, err, away)
		asked := w.asked(idp)
		assert.InDelta(t, 55, asked, 8, "calls beside each other end in any order")
		assert.Equal(t, 300-asked, w.due(idp))
	})
}

// TestLinkCheckStopGivesBack: the server stops while calls go on for longer than it waits. The
// links that were not asked for are due again before the calls end.
func TestLinkCheckStopGivesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		idp := w.add(1000, 2*time.Hour, 20*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() { ended <- w.check().Run(ctx) }()
		time.Sleep(25 * time.Second)
		cancel()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Empty(t, ended, "the calls go on")
		assert.Equal(t, 5, w.asked(idp))
		assert.Equal(t, 995, w.due(idp))
		require.NoError(t, <-ended)
		assert.Equal(t, 5, w.asked(idp))
		assert.Equal(t, 995, w.due(idp))
	})
}

// TestLinkCheckWithoutClaim: a connector that hands the same links out again does not keep the
// run going.
func TestLinkCheckWithoutClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkWorld()
		idp := w.add(3, 2*time.Hour, time.Second)
		c := w.check()
		c.Claim = func(context.Context) ([]*testLink, error) { w.claims++; return w.links, nil }
		require.NoError(t, c.Run(t.Context()))
		assert.Equal(t, 3, w.asked(idp))
		assert.Equal(t, 2, w.claims)
	})
}

// TestLinkCheckOutOfTime: more slow providers than places. The run ends in time, and every link
// that it claimed and did not ask for is due again. So it is when the server stops.
func TestLinkCheckOutOfTime(t *testing.T) {
	for name, stop := range map[string]time.Duration{"the time of the job": testTimeout, "a server that stops": 20 * time.Second} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newLinkWorld()
				for range 40 {
					w.add(40, 2*time.Hour, 9*time.Second)
				}
				ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
				defer cancel()
				time.AfterFunc(stop, cancel)
				start := time.Now()
				err := w.check().Run(ctx)
				assert.Less(t, time.Since(start), testTimeout)
				require.NoError(t, err, "no call is cut")
				asked := 0
				for _, l := range w.links {
					asked += len(l.asked)
					assert.Equal(t, len(l.asked) == 0, time.Since(l.checked) > testAfter, "due again unless asked")
				}
				assert.Greater(t, asked, 30)
				assert.Less(t, asked, len(w.links))
			})
		})
	}
}
