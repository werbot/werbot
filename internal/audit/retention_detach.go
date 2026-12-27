package audit

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
)

// owner is a connection as werbot_owner, the owner of the parent (Ruling C8),
// whose waits for a lock end after organizationLockTimeout.
//
// Ruling R13: DETACH … CONCURRENTLY cannot run in a transaction block, so
// this is the one place outside dbx (system work, ReasonRetention). It reads no rows.
func (r *Retention) owner(ctx context.Context) (*pgx.Conn, error) {
	cfg := r.pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["lock_timeout"] = organizationLockTimeout
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "SET ROLE werbot_owner"); err != nil {
		return nil, errors.Join(err, conn.Close(context.WithoutCancel(ctx)))
	}
	return conn, nil
}

// detach detaches an attached partition, or finishes an interrupted detach;
// a detached table is left as it is.
func (r *Retention) detach(ctx context.Context, m month) error {
	conn, err := r.owner(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	pending, err := dbq.New(conn).DetachPending(ctx, m.name)
	if err != nil || len(pending) == 0 {
		return err
	}
	mode := " CONCURRENTLY"
	if pending[0] {
		mode = " FINALIZE"
	}
	_, err = conn.Exec(ctx, m.alter("DETACH")+mode)
	return err
}

// attach makes the table of m a partition again after a detach, also one that was
// interrupted; an attached one is left as it is. DETACH … CONCURRENTLY left a
// constraint with the bounds of the month, so no row is read.
func (r *Retention) attach(ctx context.Context, m month) error {
	conn, err := r.owner(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	pending, err := dbq.New(conn).DetachPending(ctx, m.name)
	if err != nil || len(pending) > 0 && !pending[0] {
		return err
	}
	if len(pending) > 0 {
		if _, err := conn.Exec(ctx, m.alter("DETACH")+" FINALIZE"); err != nil {
			return err
		}
	}
	_, err = conn.Exec(ctx, m.alter("ATTACH")+" FOR VALUES FROM ('"+m.start().Format(time.RFC3339)+"') TO ('"+m.end.Format(time.RFC3339)+"')")
	return err
}

// alter is ALTER TABLE with verb, ATTACH or DETACH, of the partition m.
func (m month) alter(verb string) string {
	return "ALTER TABLE " + pgx.Identifier{m.parent}.Sanitize() + " " + verb + " PARTITION " + pgx.Identifier{m.name}.Sanitize()
}

// retryLock runs fn again after a lock timeout, waiting 100 ms doubling up to
// 5 s, until it succeeds, fails otherwise or ctx ends.
func retryLock(ctx context.Context, fn func() error) error {
	wait := 100 * time.Millisecond
	for {
		err := fn()
		if !isLockTimeout(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		wait = min(2*wait, 5*time.Second)
	}
}
