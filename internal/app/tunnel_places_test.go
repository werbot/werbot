package app

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
)

// queued is how many starts of the person hold or await a place, in org (uuid.Nil: in all).
func (p *startPlaces) queued(org, user uuid.UUID) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if q := p.of[placeKey{org, user}]; q != nil {
		return q.starts
	}
	return 0
}

// people is how many queues there are.
func (p *startPlaces) people() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.of)
}

// fill takes every place of the person in org.
func (p *startPlaces) fill(t *testing.T, org, user uuid.UUID) (free func()) {
	t.Helper()
	var all []func()
	for range startsAtOnce {
		done, err := p.take(t.Context(), org, user)
		require.NoError(t, err)
		all = append(all, done)
	}
	return func() {
		for _, done := range all {
			done()
		}
	}
}

// The starts of a person get their places in the order in which they came, startsAtOnce at
// a time; those of another person do not wait for them.
func TestStartPlacesOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, org, user := newStartPlaces(), uuid.New(), uuid.New()
		free := p.fill(t, org, user)
		type placed struct {
			start int
			done  func()
		}
		got := make(chan placed, 5)
		for i := range cap(got) {
			go func() {
				done, err := p.take(t.Context(), org, user)
				assert.NoError(t, err)
				got <- placed{i, done}
			}()
			synctest.Wait()
		}
		assert.Empty(t, got)

		done, err := p.take(t.Context(), org, uuid.New())
		require.NoError(t, err, "another person")
		done()

		free()
		synctest.Wait()
		require.Len(t, got, startsAtOnce)
		first, second := <-got, <-got
		assert.ElementsMatch(t, []int{0, 1}, []int{first.start, second.start})
		second.done()
		for i := startsAtOnce; i < cap(got); i++ {
			synctest.Wait()
			require.Len(t, got, 1, "one place, one start")
			next := <-got
			assert.Equal(t, i, next.start)
			next.done()
		}
		first.done()
		assert.Zero(t, p.people(), "nobody without a start is kept")
	})
}

// A start that waits leaves with its call and does not hold up those behind it.
func TestStartPlacesCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, org, user := newStartPlaces(), uuid.New(), uuid.New()
		free := p.fill(t, org, user)
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() { _, err := p.take(ctx, org, user); errs <- err }()
		synctest.Wait()
		go func() {
			done, err := p.take(t.Context(), org, user)
			if err == nil {
				done()
			}
			errs <- err
		}()
		synctest.Wait()
		require.Equal(t, startsAtOnce+2, p.queued(org, user))
		cancel()
		require.ErrorIs(t, <-errs, context.Canceled)
		free()
		require.NoError(t, <-errs)
		assert.Zero(t, p.people())
	})
}

// maxQueuedStarts starts of a person wait in an organization; one more is refused at once
// as a call to try again. The other organizations of the person are not refused for it and
// have places left, startsInAll for all of them together.
func TestStartPlacesBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, a, b, c, user := newStartPlaces(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		free := p.fill(t, a, user)
		ctx, cancel := context.WithCancel(t.Context())
		for range maxQueuedStarts {
			go func() { _, err := p.take(ctx, a, user); assert.ErrorIs(t, err, context.Canceled) }()
		}
		synctest.Wait()
		_, err := p.take(t.Context(), a, user)
		require.ErrorIs(t, err, errTooManyStarts)
		require.Equal(t, startsAtOnce+maxQueuedStarts, p.queued(a, user))

		freeB := p.fill(t, b, user)
		got := make(chan error, 1)
		go func() {
			done, err := p.take(t.Context(), c, user)
			if err == nil {
				done()
			}
			got <- err
		}()
		synctest.Wait()
		assert.Empty(t, got, "all places are taken in two other organizations")
		assert.Equal(t, startsInAll+1, p.queued(uuid.Nil, user), "only those with a place in their organization")
		cancel()
		free()
		require.NoError(t, <-got)
		freeB()
		synctest.Wait()
		assert.Zero(t, p.people())
	})
}

// A start gives its places back also when it panics.
func TestStartPlaceAfterPanic(t *testing.T) {
	s := tunnelSessions{Service: (*session.Service)(nil), starts: newStartPlaces()}
	assert.Panics(t, func() {
		_, _ = s.startPlaced(t.Context(), t.Context(), session.Start{OrgID: uuid.New(), UserID: uuid.New()})
	})
	assert.Zero(t, s.starts.people())
}

// The refusal reads as busy: a gateway tells its user to try again and reports no denial.
func TestTooManyStartsIsUnavailable(t *testing.T) {
	assert.Equal(t, errTooManyStarts, apperr.ToConnect(actionError(errTooManyStarts)))
	assert.EqualError(t, errTooManyStarts, "unavailable: too many starts at once, try again")
}
