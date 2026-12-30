package dbx_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestAgain: what is tried again, how often and for how long, on the clock of synctest.
func TestAgain(t *testing.T) {
	lockTimeout, statementTimeout, other := &pgconn.PgError{Code: "55P03"}, &pgconn.PgError{Code: "57014"}, &pgconn.PgError{Code: "40001"}
	busy := errors.New("nothing has changed")
	untilStopped := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	is := func(err error) func(context.Context) error { return func(context.Context) error { return err } }
	for name, c := range map[string]struct {
		tries    []func(context.Context) error
		cancel   time.Duration // of the call; 0: never
		want     error
		min, max time.Duration
	}{
		"at once":                  {tries: []func(context.Context) error{is(nil)}},
		"another error":            {tries: []func(context.Context) error{is(other)}, want: other},
		"busy once":                {tries: []func(context.Context) error{is(lockTimeout), is(nil)}, min: 200 * time.Millisecond, max: 400 * time.Millisecond},
		"busy, then another error": {tries: []func(context.Context) error{is(statementTimeout), is(other)}, want: other, min: 200 * time.Millisecond, max: 400 * time.Millisecond},
		"busy three times": {tries: []func(context.Context) error{is(lockTimeout), is(statementTimeout), is(lockTimeout)}, want: busy,
			min: 400 * time.Millisecond, max: 800 * time.Millisecond},
		"one try without an end": {tries: []func(context.Context) error{untilStopped}, want: busy, min: 8 * time.Second, max: 8 * time.Second},
		"the last one without an end": {tries: []func(context.Context) error{is(lockTimeout), untilStopped}, want: busy,
			min: 8 * time.Second, max: 8 * time.Second},
		"the call ends in a try": {tries: []func(context.Context) error{untilStopped}, cancel: time.Second, want: context.Canceled,
			min: time.Second, max: time.Second},
		"the database ends the statement of a call that ended": {tries: []func(context.Context) error{
			func(ctx context.Context) error { <-ctx.Done(); return statementTimeout }}, cancel: time.Second, want: statementTimeout, min: time.Second, max: time.Second},
		"the call ends in the pause": {tries: []func(context.Context) error{is(lockTimeout)}, cancel: 100 * time.Millisecond, want: context.Canceled,
			min: 100 * time.Millisecond, max: 100 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if c.cancel > 0 {
					time.AfterFunc(c.cancel, cancel)
				}
				begun, open, start := 0, false, time.Now()
				err := dbx.Again(ctx, busy, func(_ context.Context, fn func(pgx.Tx) error) error {
					assert.False(t, open, "the try before is over")
					begun++
					open = true
					defer func() { open = false }()
					return fn(nil)
				}, func(ctx context.Context, _ pgx.Tx) error { return c.tries[begun-1](ctx) })
				assert.Equal(t, c.want, err)
				assert.Len(t, c.tries, begun)
				assert.GreaterOrEqual(t, time.Since(start), c.min)
				assert.LessOrEqual(t, time.Since(start), c.max)
			})
		})
	}
}

// TestAgainCommits: the limit does not cut a COMMIT, whose outcome nobody would know.
func TestAgainCommits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		err := dbx.Again(t.Context(), errors.New("nothing has changed"), func(ctx context.Context, fn func(pgx.Tx) error) error {
			if err := fn(nil); err != nil {
				return err
			}
			time.Sleep(time.Minute) // the COMMIT
			return ctx.Err()
		}, func(context.Context, pgx.Tx) error { return nil })
		assert.NoError(t, err)
	})
}

// TestAgainCommitFails: a COMMIT that the database gave up is tried again like a
// statement, but not when the limit is over by then.
func TestAgainCommitFails(t *testing.T) {
	busy := errors.New("nothing has changed")
	for commit, tries := range map[time.Duration]int{time.Second: 3, 9 * time.Second: 1} {
		synctest.Test(t, func(t *testing.T) {
			begun, start := 0, time.Now()
			err := dbx.Again(t.Context(), busy, func(_ context.Context, fn func(pgx.Tx) error) error {
				begun++
				assert.NoError(t, fn(nil))
				time.Sleep(commit)
				return &pgconn.PgError{Code: "55P03"}
			}, func(context.Context, pgx.Tx) error { return nil })
			assert.Equal(t, busy, err)
			assert.Equal(t, tries, begun)
			assert.Less(t, time.Since(start), 10*time.Second)
		})
	}
}
