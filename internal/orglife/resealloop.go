package orglife

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

const (
	firstWait = time.Minute
	longWait  = time.Hour
	quietWait = 24 * time.Hour // also how long nothing may be found before it
)

// KeepResealed calls EnqueueReseal until ctx ends: at once, and then again and
// again, because a server of an earlier release that still runs writes secrets
// with the installation key. keyID is the id of the current installation key.
//
// It logs what it finds when that changes, and every quietWait while something
// is left.
func KeepResealed(ctx context.Context, pool *pgxpool.Pool, client *river.Client[pgx.Tx], keyID string, logger *slog.Logger) {
	l := looker{pool: pool, client: client, keyID: keyID, logger: logger, now: true}
	for p := (pace{}); ; {
		settled := l.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(p.next(settled)):
		}
	}
}

// looker is what KeepResealed keeps between two looks.
type looker struct {
	pool   *pgxpool.Pool
	client *river.Client[pgx.Tx]
	keyID  string
	logger *slog.Logger
	now    bool // no look has gone through since the start
	said   report
}

// look calls EnqueueReseal once and reports whether nothing is left.
func (l *looker) look(ctx context.Context) (settled bool) {
	left, err := EnqueueReseal(ctx, l.pool, l.client, l.keyID, l.now)
	if ctx.Err() != nil {
		return false
	}
	if !errors.Is(err, errNoLook) {
		l.now = false
	}
	if !errors.Is(err, errElsewhere) && l.said.changed(left, err, time.Now()) {
		l.said.log(ctx, l.logger)
	}
	return left == 0 && err == nil
}

// pace is the wait between two looks: a minute that doubles up to an hour
// while something is left, then an hour, and a day once nothing was found for
// a day.
type pace struct{ wait, quiet time.Duration }

func (p *pace) next(settled bool) time.Duration {
	if !settled {
		p.wait, p.quiet = min(max(2*p.wait, firstWait), longWait), 0
		return p.wait
	}
	p.wait = 0
	if p.quiet >= quietWait {
		return quietWait
	}
	p.quiet += longWait
	return longWait
}

// report is what KeepResealed logged last.
type report struct {
	left int
	err  error
	at   time.Time
}

func (r *report) changed(left int, err error, now time.Time) bool {
	same := !r.at.IsZero() && r.left == left && text(r.err) == text(err)
	settled := left == 0 && err == nil
	if same && (settled || now.Sub(r.at) < quietWait) {
		return false
	}
	*r = report{left: left, err: err, at: now}
	return true
}

func text(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (r *report) log(ctx context.Context, logger *slog.Logger) {
	switch {
	case r.err != nil:
		logger.ErrorContext(ctx, "cannot tell which stored secrets still have the installation key", "organizations", r.left, "err", r.err)
	case r.left > 0:
		logger.InfoContext(ctx, "moving stored secrets to the keys of their organizations", "organizations", r.left)
	default:
		logger.InfoContext(ctx, "stored secrets of all organizations are sealed with their own keys")
	}
}
