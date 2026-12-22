package session

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk/recordings"
)

// Locks are the recording lock hooks of the modules. Hooks are added while
// the modules initialize, before any recording is finished; a nil *Locks has
// no hooks.
type Locks struct{ hooks []lockHook }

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
// license and the plan. An error keeps the recording: (true, err).
func (l *Locks) Held(ctx context.Context, r recordings.Recording) (bool, error) {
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
