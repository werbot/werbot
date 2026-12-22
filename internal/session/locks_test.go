package session_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

func on(context.Context, uuid.UUID) bool  { return true }
func off(context.Context, uuid.UUID) bool { return false }

func TestLocks(t *testing.T) {
	ctx, r := t.Context(), recordings.Recording{SessionID: uuid.New()}
	var none *session.Locks
	assert.False(t, none.Any(), "nil Locks: no hooks")
	until, err := none.OnFinish(ctx, r)
	require.NoError(t, err)
	assert.Zero(t, until)
	held, err := none.Held(ctx, r)
	require.NoError(t, err)
	assert.False(t, held)

	l := session.NewLocks()
	assert.False(t, l.Any())
	t0 := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b, unlicensed := &fakeHook{until: t0.Add(24 * time.Hour)}, &fakeHook{until: t0.Add(48 * time.Hour)}, &fakeHook{until: t0.Add(96 * time.Hour), held: true}
	l.Add(a, on)
	l.Add(b, on)
	l.Add(unlicensed, off)
	assert.True(t, l.Any())

	until, err = l.OnFinish(ctx, r)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(48*time.Hour), until, "the latest of the enforced hooks")
	assert.Len(t, a.finishes(), 1)
	assert.Empty(t, unlicensed.finishes(), "a hook without its grant locks nothing")

	held, err = l.Held(ctx, r)
	require.NoError(t, err)
	assert.True(t, held, "a hold outlives its grant")

	unlicensed.windows = []recordings.Window{{OrgID: uuid.New(), From: t0, To: t0.Add(time.Hour)}}
	a.windows = []recordings.Window{{OrgID: uuid.New(), From: t0, To: t0.Add(2 * time.Hour)}}
	w, err := l.HoldWindows(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, append(a.windows, unlicensed.windows...), w, "every hook's windows, grant or not")

	b.err = errors.New("bucket down")
	_, err = l.OnFinish(ctx, r)
	require.ErrorContains(t, err, "bucket down")

	unlicensed.held, unlicensed.heldErr = false, errors.New("db down")
	held, err = l.Held(ctx, r)
	require.Error(t, err)
	assert.True(t, held, "an error keeps the recording")
	_, err = l.HoldWindows(ctx)
	require.ErrorContains(t, err, "db down")
}

func (e *lockEnv) retainUntil(t *testing.T) *time.Time {
	t.Helper()
	var until *time.Time
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT retain_until FROM recording WHERE session_id = $1", e.sid).Scan(&until))
	return until
}

func TestRecordingLockJob(t *testing.T) {
	t0 := time.Now().Add(time.Hour).Truncate(time.Second)
	t.Run("latest of the enforced hooks", func(t *testing.T) {
		e := newLockEnv(t)
		a, b, unlicensed := &fakeHook{until: t0.Add(24 * time.Hour)}, &fakeHook{until: t0.Add(48 * time.Hour)}, &fakeHook{until: t0.Add(96 * time.Hour)}
		e.locks.Add(a, on)
		e.locks.Add(b, on)
		e.locks.Add(unlicensed, off)
		e.finished(t)
		e.runLockJob(t, "completed")
		require.NotNil(t, e.retainUntil(t))
		assert.True(t, t0.Add(48*time.Hour).Equal(*e.retainUntil(t)))
		require.Len(t, a.finishes(), 1)
		assert.Equal(t, e.sid, a.finishes()[0].SessionID)
		assert.Len(t, a.finishes()[0].Objects, 4, "3 chunks and the manifest")
		assert.Empty(t, unlicensed.finishes())
	})
	t.Run("a later retention stays", func(t *testing.T) {
		e := newLockEnv(t)
		e.locks.Add(&fakeHook{until: t0}, on)
		e.finished(t)
		_, err := e.sys.Exec(t.Context(), "UPDATE recording SET retain_until = $2 WHERE session_id = $1", e.sid, t0.Add(72*time.Hour))
		require.NoError(t, err)
		e.runLockJob(t, "completed")
		assert.True(t, t0.Add(72*time.Hour).Equal(*e.retainUntil(t)))
	})
	t.Run("no rule matched", func(t *testing.T) {
		e := newLockEnv(t)
		e.locks.Add(&fakeHook{}, on)
		e.finished(t)
		e.runLockJob(t, "completed")
		assert.Nil(t, e.retainUntil(t))
	})
	t.Run("hook error retries", func(t *testing.T) {
		e := newLockEnv(t)
		h := &fakeHook{until: t0, err: errors.New("bucket down")}
		e.locks.Add(h, on)
		e.finished(t)
		e.runLockJob(t, "retryable")
		assert.Nil(t, e.retainUntil(t))
	})
}

// TestLocksFollowOrgGrant: a hook locks the recordings of the organizations
// that have its function; the holds of every organization are asked.
func TestLocksFollowOrgGrant(t *testing.T) {
	ctx, a, b := t.Context(), uuid.New(), uuid.New()
	until := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	h := &fakeHook{until: until, held: true, windows: []recordings.Window{{OrgID: b}}}
	l := session.NewLocks()
	l.Add(h, func(_ context.Context, orgID uuid.UUID) bool { return orgID == a })

	got, err := l.OnFinish(ctx, recordings.Recording{OrgID: a, SessionID: uuid.New()})
	require.NoError(t, err)
	assert.Equal(t, until, got, "positive control: A has the function")
	inB := recordings.Recording{OrgID: b, SessionID: uuid.New()}
	got, err = l.OnFinish(ctx, inB)
	require.NoError(t, err)
	assert.Zero(t, got)
	require.Len(t, h.finishes(), 1, "OnFinish is not called for B")
	assert.Equal(t, a, h.finishes()[0].OrgID)

	held, err := l.Held(ctx, inB)
	require.NoError(t, err)
	assert.True(t, held, "a hold of B outlives its plan")
	assert.Equal(t, 1, h.helds)
	w, err := l.HoldWindows(ctx)
	require.NoError(t, err)
	assert.Equal(t, h.windows, w)
}
