package orgkey_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

const startPurge = "UPDATE organization SET state = 'pending_deletion', purge_after = now(), purge_started_at = now() WHERE id = $1"

// TestNoNewKeyDuringPurge: once the purge of an organization began, it gets no key,
// whoever asks for one: the one that the purge destroys is the last. Until then
// the key goes on working, and B gets one as before.
func TestNoNewKeyDuringPurge(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	old := seal(t, k, r.a, "old")
	r.exec(t, startPurge, r.a)
	seal(t, k, r.a, "with the key of before")
	r.deleteKey(t, r.a)
	k.Forget(r.a)

	refused := func(k *orgkey.Keys) {
		t.Helper()
		_, _, err := k.Seal(t.Context(), r.a, []byte("late"))
		require.ErrorIs(t, err, orgstate.ErrPurging)
		_, _, err = k.AEAD(t.Context(), r.a, orgkey.PurposeExport, uuid.New())
		require.ErrorIs(t, err, orgstate.ErrPurging)
		_, err = k.Open(t.Context(), r.a, old.ct, old.keyID)
		require.ErrorIs(t, err, orgkey.ErrNoKey)
	}
	refused(k)
	refused(r.replica(t, r.box))
	assert.Empty(t, r.row(t, r.a))
	opens(t, k, r.b, seal(t, k, r.b, "of b"), "of b")
}

// TestNewKeyWaitsForPurge: a key that is made while the purge begins waits for it
// and is refused; without a commit it is made.
func TestNewKeyWaitsForPurge(t *testing.T) {
	for name, commit := range map[string]bool{"begun": true, "rolled back": false} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			tx, err := r.sys.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE", r.a) // as the purge does
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), startPurge, r.a)
			require.NoError(t, err)
			k, done := r.replica(t, r.box), make(chan error, 1)
			go func() {
				_, _, err := k.Seal(t.Context(), r.a, []byte("late"))
				done <- err
			}()
			r.waiting(t)
			if commit {
				require.NoError(t, tx.Commit(t.Context()))
				require.ErrorIs(t, <-done, orgstate.ErrPurging)
				assert.Empty(t, r.row(t, r.a))
				return
			}
			require.NoError(t, tx.Rollback(t.Context()))
			require.NoError(t, <-done)
			assert.NotEmpty(t, r.row(t, r.a))
		})
	}
}
