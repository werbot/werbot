package session

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk"
)

// endHook is a session hook of a module; active reports whether the grant of
// an organization lets it run, read on every close.
type endHook struct {
	h      sdk.SessionHook
	active func(ctx context.Context, orgID uuid.UUID) bool
}

// errHookPanic is a panic of a hook.
var errHookPanic = errors.New("session hook panicked")

// The savepoint each hook runs in. ROLLBACK TO also ends the savepoint of
// the pgx.Tx the hook gets and any it began, and works in a transaction a
// failed statement of the hook left aborted.
const (
	hookSavepoint = "SAVEPOINT session_hook"
	hookRollback  = "ROLLBACK TO SAVEPOINT session_hook"
	hookRelease   = "RELEASE SAVEPOINT session_hook"
)

// AddEndHook adds h, told about every session of an organization a close path
// closes while active reports true for it. Hooks are added while the modules
// initialize, before any session closes.
func (s *Service) AddEndHook(h sdk.SessionHook, active func(ctx context.Context, orgID uuid.UUID) bool) {
	s.hooks = append(s.hooks, endHook{h, active})
}

// activeHooks returns the hooks the grant of orgID lets run. A close path
// calls it before its transaction opens: active may ask the source of plans,
// which may need a connection.
func (s *Service) activeHooks(ctx context.Context, orgID uuid.UUID) []sdk.SessionHook {
	var out []sdk.SessionHook
	for _, h := range s.hooks {
		if h.active(ctx, orgID) {
			out = append(out, h.h)
		}
	}
	return out
}

// runEndHooks tells hooks (activeHooks) about session id of orgID, just closed
// in tx: its info is read once, each hook runs in its own savepoint. A failed
// read or hook rolls back only its savepoint and is logged by feature,
// without session data, so the close commits. Without hooks it runs no
// statement.
func runEndHooks(ctx context.Context, tx pgx.Tx, hooks []sdk.SessionHook, orgID, id uuid.UUID) {
	if len(hooks) == 0 {
		return
	}
	var info sdk.SessionInfo
	readErr := isolated(ctx, tx, func(sp pgx.Tx) (err error) {
		info, err = readInfo(ctx, sp, orgID, id)
		return err
	})
	for _, h := range hooks {
		err := readErr
		if err == nil {
			err = isolated(ctx, tx, func(sp pgx.Tx) error { return h.OnEnd(ctx, sp, info) })
		}
		if err != nil {
			slog.ErrorContext(ctx, "session hook failed", "feature", string(h.Feature()))
		}
	}
}

// isolated runs fn in a savepoint of tx and releases it. An error or a panic
// of fn, or a failed statement fn left behind (the release fails), rolls the
// savepoint back, so tx stays usable; fn gets a nested pgx.Tx whose Commit or
// Rollback never ends tx.
func isolated(ctx context.Context, tx pgx.Tx, fn func(pgx.Tx) error) (err error) {
	if _, err := tx.Exec(ctx, hookSavepoint); err != nil {
		return err
	}
	defer func() {
		if recover() != nil {
			err = errHookPanic
		}
		if err == nil {
			_, err = tx.Exec(ctx, hookRelease)
		}
		if err != nil {
			_, _ = tx.Exec(ctx, hookRollback) // a failure here fails the close's own statements
			_, _ = tx.Exec(ctx, hookRelease)
		}
	}()
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	return fn(sp)
}
