package modules

import (
	"context"
	"fmt"
	"regexp"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/sdk"
)

const (
	// LeaderRetry is the pause between two tries to become a leader, and
	// after a leader's fn returned.
	LeaderRetry = 5 * time.Second
	// LeaderCheck is how often a leader checks its connection.
	LeaderCheck = 15 * time.Second
	// releaseTimeout bounds the unlock and close of a leader connection.
	releaseTimeout = 5 * time.Second
)

const (
	lockSQL   = `SELECT pg_try_advisory_lock(hashtextextended('werbot_leader:' || $1, 0))`
	unlockSQL = `SELECT pg_advisory_unlock(hashtextextended('werbot_leader:' || $1, 0))`
)

var leaderName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// leaderFn is a registered leader: fn under the lock key "<module>/<name>".
type leaderFn struct {
	key string
	fn  func(ctx context.Context) error
}

type leader struct {
	m    *module
	name string
}

func (m *module) Leader(name string) sdk.Leader {
	if !leaderName.MatchString(name) {
		panic(`sdk: invalid leader name "` + name + `"`)
	}
	return leader{m, name}
}

// Run registers fn. ctx is Init's: the server's lifetime and the module
// grant bound fn.
func (l leader) Run(_ context.Context, fn func(ctx context.Context) error) {
	l.m.mustInit("Leader.Run")
	if fn == nil {
		panic(`sdk: nil leader "` + l.name + `"`)
	}
	l.m.bg.leaders = append(l.m.bg.leaders, leaderFn{key: l.m.m.Name + "/" + l.name, fn: fn})
}

// lead runs l whenever this server holds its lock, until ctx ends.
func (m *module) lead(ctx context.Context, l leaderFn) {
	for {
		if err := hold(ctx, m.host.cfg.Pool, l); err != nil && ctx.Err() == nil {
			m.logger.Warn("module leader", "leader", l.key, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(LeaderRetry):
		}
	}
}

// hold tries the lock of l on a dedicated connection outside the pool and,
// once held, runs l.fn until it returns. It returns nil when another server
// holds the lock.
func hold(ctx context.Context, pool *pgxpool.Pool, l leaderFn) error {
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	held := false
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if held {
			_, _ = conn.Exec(rctx, unlockSQL, l.key)
		}
		_ = conn.Close(rctx) // closing frees the lock too
	}()
	if err := conn.QueryRow(ctx, lockSQL, l.key).Scan(&held); err != nil || !held {
		return err
	}
	return watch(ctx, conn, l.fn)
}

// watch runs fn and checks conn every LeaderCheck: a failed check cancels
// fn. It returns once fn returned, so the lock outlives fn. A panic of fn
// is its error.
func watch(ctx context.Context, conn *pgx.Conn, fn func(ctx context.Context) error) error {
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("leader panic: %v\n%s", r, debug.Stack())
			}
		}()
		done <- fn(fctx)
	}()
	tick := time.NewTicker(LeaderCheck)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-tick.C:
			if err := ping(fctx, conn); err != nil {
				cancel()
				<-done
				return fmt.Errorf("leader connection: %w", err)
			}
		}
	}
}

// ping checks conn within releaseTimeout: a half-open connection must not
// keep a leader running while another server may take the lock.
func ping(ctx context.Context, conn *pgx.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	_, err := conn.Exec(ctx, "SELECT 1")
	return err
}
