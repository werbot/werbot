package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk/recordings"
)

// Locks are the recording lock hooks of the modules. Hooks are added while
// the modules initialize, before any recording is finished; a nil *Locks has
// no hooks.
type Locks struct {
	hooks []lockHook
	left  func(ctx context.Context, orgID uuid.UUID) (bool, error)
	holds func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lock bool) (string, error)
}

// ErrLeftHolds means that the database cannot say whether there is a legal hold, also one
// that a module left which is not here.
var ErrLeftHolds = errors.New("recording: the legal holds in the database cannot be read")

type lockHook struct {
	h       recordings.LockHook
	enforce func(ctx context.Context, orgID uuid.UUID) bool // the module's grant, read on every call
}

// NewLocks returns Locks without hooks.
func NewLocks() *Locks { return &Locks{} }

// Add adds h; enforce, asked for the organization of the recording, gates its
// OnFinish, never its holds.
func (l *Locks) Add(h recordings.LockHook, enforce func(ctx context.Context, orgID uuid.UUID) bool) {
	l.hooks = append(l.hooks, lockHook{h, enforce})
}

// WithoutHooks sets who answers Held while there is no hook: held says whether a module
// that this build does not have left a legal hold of the organization. Which recordings
// such a hold names only the module knows, so it keeps every one. A hook answers alone.
func (l *Locks) WithoutHooks(held func(ctx context.Context, orgID uuid.UUID) (bool, error)) {
	l.left = held
}

// Any reports whether a hook was added, granted or not.
func (l *Locks) Any() bool { return l != nil && len(l.hooks) > 0 }

// OnFinish asks the hooks enforced for the organization of r to lock r and
// returns the latest time they keep it until; zero when no rule matched. An
// error of any hook is returned.
func (l *Locks) OnFinish(ctx context.Context, r recordings.Recording) (time.Time, error) {
	var until time.Time
	for _, h := range l.all() {
		if !h.enforce(ctx, r.OrgID) {
			continue
		}
		t, err := h.h.OnFinish(ctx, r)
		if err != nil {
			return time.Time{}, err
		}
		if t.After(until) {
			until = t
		}
	}
	return until, nil
}

// Held reports whether any hook holds r, granted or not: a hold outlives the
// license and the plan. An error keeps the recording: (true, err). Without hooks the
// answer is that of WithoutHooks, and an error of it is ErrLeftHolds.
func (l *Locks) Held(ctx context.Context, r recordings.Recording) (bool, error) {
	if l != nil && l.left != nil && !l.Any() {
		held, err := l.left(ctx, r.OrgID)
		if err != nil {
			return true, fmt.Errorf("%w: %w", ErrLeftHolds, err)
		}
		return held, nil
	}
	var errs error
	for _, h := range l.all() {
		held, err := h.h.Held(ctx, r)
		if held && err == nil {
			return true, nil
		}
		errs = errors.Join(errs, err)
	}
	return errs != nil, errs
}

// HoldWindows returns the held time ranges of every hook, granted or not.
func (l *Locks) HoldWindows(ctx context.Context) ([]recordings.Window, error) {
	var out []recordings.Window
	for _, h := range l.all() {
		w, err := h.h.HoldWindows(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, w...)
	}
	return out, nil
}

func (l *Locks) all() []lockHook {
	if l == nil {
		return nil
	}
	return l.hooks
}
