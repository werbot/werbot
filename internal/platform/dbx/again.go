package dbx

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// The bounds of Again.
const (
	againTries = 3
	againLimit = 8 * time.Second // of all tries and pauses together; the last COMMIT comes on top
	againPause = 200 * time.Millisecond
)

// Again runs fn in a transaction of begin (such as InOrg, with the context that
// begin gets) for a change that one busy moment must not stop. When the database gave up a
// wait for locks (apperr.IsBusy), it tries again in a new transaction after a pause of
// one to two againPause, in which nothing is held. After againTries, or after againLimit
// in the middle of a try, it returns busy: the words of the caller for "nothing has
// changed". Any other error, and each one after the end of ctx, returns at once. fn uses
// the context it gets and leaves nothing behind that the next try would meet.
func Again(ctx context.Context, busy error, begin func(context.Context, func(pgx.Tx) error) error, fn func(context.Context, pgx.Tx) error) error {
	end := time.Now().Add(againLimit)
	for try := 1; ; try++ {
		err := tryUntil(ctx, end, begin, fn)
		cut := errors.Is(err, context.Canceled) // by end, as ctx goes on
		if ctx.Err() != nil || !cut && !apperr.IsBusy(err) {
			return err
		}
		if try == againTries || !time.Now().Before(end) {
			slog.WarnContext(ctx, "database busy: a change is given up", "tries", try, "err", err)
			return busy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(againPause + rand.N(againPause)): //nolint:gosec // jitter, not security
		}
	}
}

// tryUntil is one try of Again: at end its context is canceled, unless fn is done. The
// COMMIT is not cut: nobody would know whether it came through. A deferred trigger that
// waits there needs a lock_timeout, as statement_timeout does not act in a COMMIT.
func tryUntil(ctx context.Context, end time.Time, begin func(context.Context, func(pgx.Tx) error) error, fn func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := time.AfterFunc(time.Until(end), cancel)
	defer limit.Stop()
	return begin(ctx, func(tx pgx.Tx) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		if !limit.Stop() {
			return context.Canceled
		}
		return nil
	})
}
