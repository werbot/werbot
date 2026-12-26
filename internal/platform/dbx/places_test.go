package dbx

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

var errVendor = errors.New("vendor")

// poolOf is a pool of n connections, none of them open.
func poolOf(t *testing.T, n int32) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://nobody@127.0.0.1:1/none")
	require.NoError(t, err)
	cfg.MaxConns = n
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// TestShares: all places together leave connections of each pool of four or more, and the
// table of docs/scaling.md has these numbers.
func TestShares(t *testing.T) {
	sizes := func(n int32) (all [3]int, each [3][]int) {
		pool := poolOf(t, n)
		for i, p := range []*Places{RequestPlaces(pool), EmergencyPlaces(pool), MemberPlaces(pool)} {
			all[i], each[i] = cap(p.all), p.each
		}
		return all, each
	}
	for n, want := range map[int32][3]int{1: {1, 1, 1}, 4: {1, 1, 1}, 10: {2, 1, 2}, 20: {5, 2, 4}, 64: {16, 8, 12}} {
		all, _ := sizes(n)
		assert.Equal(t, want, all, "requests, break-glass and changes of members with %d connections", n)
	}
	for n := int32(4); n <= 200; n++ {
		all, each := sizes(n)
		assert.LessOrEqual(t, all[0]+all[1]+all[2], int(n)*3/4, "%d connections", n)
		assert.Equal(t, [3][]int{{max(1, all[0]/2)}, {1, max(1, all[1]/2)}, {1}}, each, "%d connections", n)
	}
}

// TestGroupShares: changes of groups have a share of each pool, an organization has one of them.
// The table of docs/scaling.md has these numbers.
func TestGroupShares(t *testing.T) {
	for n, want := range map[int32]int{4: 1, 10: 1, 20: 2, 64: 6} {
		p := GroupPlaces(poolOf(t, n))
		assert.Equal(t, want, cap(p.all), "%d connections", n)
		assert.Equal(t, []int{1}, p.each)
	}
}

// TestReadShares: the reads before a session starts have a share of each pool, nobody has all
// of it, and with the others they leave connections of each pool of ten or more. The table of
// docs/scaling.md has these numbers.
func TestReadShares(t *testing.T) {
	for n, want := range map[int32][3]int{4: {2, 1, 1}, 10: {2, 1, 1}, 20: {4, 1, 2}, 64: {12, 3, 6}} {
		p := ReadPlaces(poolOf(t, n))
		assert.Equal(t, want, [3]int{cap(p.all), p.each[0], p.each[2]}, "all, of a person, of an organization with %d connections", n)
	}
	for n := int32(1); n <= 200; n++ {
		pool := poolOf(t, n)
		p, taken := ReadPlaces(pool), 0
		for _, one := range []*Places{RequestPlaces(pool), EmergencyPlaces(pool), MemberPlaces(pool), GroupPlaces(pool), p} {
			taken += cap(one.all)
		}
		assert.Positive(t, p.each[0], "%d connections", n)
		assert.LessOrEqual(t, p.each[0], p.each[2], "%d connections", n)
		assert.LessOrEqual(t, 2*p.each[2], cap(p.all), "%d connections", n)
		if n >= 10 {
			assert.Less(t, taken, int(n), "%d connections", n)
		}
	}
}

// waits runs a call of who that stays in its place until end is closed.
func waits(p *Places, ctx context.Context, who []uuid.UUID, end <-chan struct{}) (in <-chan struct{}, done <-chan error) { //nolint:revive // the places first, as in a method
	entered, answer := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		answer <- p.Do(ctx, who, func() error {
			entered <- struct{}{}
			<-end
			return nil
		})
	}()
	return entered, answer
}

// TestPlacesOfOneLeaveOthers: while somebody has all of the own places, others go on, and
// the next own call waits. It gets the place that comes free, or gives up after placeWait
// with an error that says so and that the callers take for a busy database.
func TestPlacesOfOneLeaveOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, a, b := NewPlaces(2, 1), uuid.New(), uuid.New()
		end := make(chan struct{})
		in, first := waits(p, t.Context(), []uuid.UUID{a}, end)
		<-in
		begin := time.Now()
		require.NoError(t, p.Do(t.Context(), []uuid.UUID{b}, func() error { return nil }))
		assert.Zero(t, time.Since(begin), "b does not wait for a")

		err := p.Do(t.Context(), []uuid.UUID{a}, func() error { t.Error("no place"); return nil })
		require.ErrorIs(t, err, ErrNoPlace)
		assert.Equal(t, placeWait, time.Since(begin))
		assert.True(t, apperr.IsBusy(err))
		require.ErrorIs(t, err, apperr.ErrUnavailable)

		in, second := waits(p, t.Context(), []uuid.UUID{a}, end)
		synctest.Wait()
		require.Empty(t, in)
		close(end)
		<-in
		require.NoError(t, <-first)
		require.NoError(t, <-second)
	})
}

// TestPlacesWaitInAll: placeWait is for the whole call, also when it waits for its own place
// first and then for one of all.
func TestPlacesWaitInAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, a, b := NewPlaces(1, 1), uuid.New(), uuid.New()
		end := make(chan struct{})
		in, holder := waits(p, t.Context(), []uuid.UUID{b}, end)
		<-in
		_, first := waits(p, t.Context(), []uuid.UUID{a}, end) // has the own place of a until it gives up
		time.Sleep(3 * time.Second)
		begin := time.Now()
		require.ErrorIs(t, p.Do(t.Context(), []uuid.UUID{a}, func() error { return nil }), ErrNoPlace)
		assert.Equal(t, placeWait, time.Since(begin))
		require.ErrorIs(t, <-first, ErrNoPlace)
		close(end)
		require.NoError(t, <-holder)
	})
}

// TestPlacesOfTwoOwners: a call that names a person and an organization needs a place of
// both, and holds up nobody else while it waits.
func TestPlacesOfTwoOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPlaces(4, 1, 2)
		ann, bob, joe, a, b := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
		run := func(who ...uuid.UUID) time.Duration {
			begin := time.Now()
			err := p.Do(t.Context(), who, func() error { return nil })
			assert.Equal(t, time.Since(begin) == 0, err == nil)
			return time.Since(begin)
		}
		end := make(chan struct{})
		in, first := waits(p, t.Context(), []uuid.UUID{ann, a}, end)
		<-in
		assert.Equal(t, placeWait, run(ann, b), "the person has a place")
		assert.Zero(t, run(bob, a), "the organization has another one")
		in, second := waits(p, t.Context(), []uuid.UUID{bob, a}, end)
		<-in
		assert.Equal(t, placeWait, run(joe, a), "the organization has none left")
		assert.Zero(t, run(joe, b))
		close(end)
		require.NoError(t, <-first)
		require.NoError(t, <-second)
		assert.Empty(t, p.of)
	})
}

// TestPlacesQueue: calls of others get the places in the order in which they came, and the
// second call of one does not come before the first of another.
func TestPlacesQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPlaces(1, 1)
		a, b := uuid.New(), uuid.New()
		var order []string
		run := func(who uuid.UUID, name string) {
			go func() {
				assert.NoError(t, p.Do(t.Context(), []uuid.UUID{who}, func() error { order = append(order, name); time.Sleep(time.Second); return nil }))
			}()
			synctest.Wait()
		}
		run(a, "a1")
		run(a, "a2")
		run(b, "b1")
		time.Sleep(4 * time.Second)
		synctest.Wait()
		assert.Equal(t, []string{"a1", "b1", "a2"}, order)
	})
}

// TestPlaceIsFreeAgain: however a call or a wait ends, its place is free and nobody is
// remembered.
func TestPlaceIsFreeAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, who := NewPlaces(1, 1), uuid.New()
		require.NoError(t, p.Do(t.Context(), []uuid.UUID{who}, func() error { return nil }))
		require.ErrorIs(t, p.Do(t.Context(), []uuid.UUID{who}, func() error { return errVendor }), errVendor)
		require.PanicsWithValue(t, "vendor", func() { _ = p.Do(t.Context(), []uuid.UUID{who}, func() error { panic("vendor") }) })

		end := make(chan struct{})
		in, first := waits(p, t.Context(), []uuid.UUID{who}, end)
		<-in
		for name, other := range map[string]uuid.UUID{"own": who, "all": uuid.New()} {
			ctx, cancel := context.WithCancel(t.Context())
			_, waiting := waits(p, ctx, []uuid.UUID{other}, end)
			synctest.Wait()
			begin := time.Now()
			cancel()
			require.ErrorIs(t, <-waiting, context.Canceled, name)
			assert.Zero(t, time.Since(begin), "%s: the wait ends with the call", name)
		}
		close(end)
		require.NoError(t, <-first)
		begin := time.Now()
		require.NoError(t, p.Do(t.Context(), []uuid.UUID{uuid.New()}, func() error { return nil }))
		assert.Zero(t, time.Since(begin))
		assert.Empty(t, p.of)
	})
}
