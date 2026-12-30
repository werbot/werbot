package orglife

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// runs is what a server does with the secrets of A and B: it looks, and moves
// what is left.
func (r *rig) runs(t *testing.T, k *orgkey.Keys, box *secretbox.Box) {
	t.Helper()
	_, err := EnqueueReseal(t.Context(), r.pool, r.client(t, k, slog.New(slog.DiscardHandler)), box.KeyID(), true)
	require.NoError(t, err)
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		_, err := Reseal(t.Context(), r.pool, k, org)
		require.NoError(t, err)
	}
}

// TestRotateInstallationKeyInSteps: two replicas change the installation key
// without a common stop. Each first gets the new key as a previous one, then
// each gets it as the current one with the old one as previous. Whatever they
// store and move in between, both can read everything all the time, and
// afterwards the new key alone is enough.
func TestRotateInstallationKeyInSteps(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	old, step1, step2 := newBox(t, 1), newBox(t, 1, 2), newBox(t, 2, 1)
	for i, boxes := range [][2]*secretbox.Box{{old, old}, {step1, old}, {step1, step1}, {step2, step1}, {step2, step2}} {
		keys := [2]*orgkey.Keys{r.keys(t, boxes[0]), r.keys(t, boxes[1])} // restarted: nothing cached
		for n, k := range keys {
			r.runs(t, k, boxes[n])
			for _, reader := range [2]*orgkey.Keys{r.keys(t, boxes[0]), r.keys(t, boxes[1])} {
				r.requireMoved(t, reader, r.a)
				r.requireMoved(t, reader, r.b)
			}
			ct, id, err := boxes[n].Seal([]byte("of an account"))
			require.NoError(t, err)
			for _, reader := range boxes {
				_, err := reader.Open(ct, id)
				require.NoError(t, err, "step %d: a value of the installation", i)
			}
			sealed, id, err := k.Seal(t.Context(), r.a.ID, []byte("new"))
			require.NoError(t, err)
			_, err = keys[1-n].Open(t.Context(), r.a.ID, sealed, id)
			require.NoError(t, err, "step %d", i)
		}
	}
	assert.Equal(t, 0, one[int](t, r, "SELECT count(*) FROM org_key WHERE wrap_key_id <> $1", step2.KeyID()))
	alone := r.keys(t, newBox(t, 2))
	r.requireMoved(t, alone, r.a)
	r.requireMoved(t, alone, r.b)
}

// TestRotateInstallationKeyAtOnce: one replica gets the new key while the other
// one has never seen it. The other one goes on with the data keys it remembers
// and answers an error for the rest; it changes nothing, and with the new key
// it reads everything again.
func TestRotateInstallationKeyAtOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.runs(t, r.keys(t, r.box), r.box)
	behind := r.keys(t, r.box) // remembers A only
	c := r.col(t, "workload_ca")
	open := func(k *orgkey.Keys, org uuid.UUID) error {
		v := r.value(t, org, c, "ciphertext")
		_, err := k.Open(t.Context(), org, v.ct, v.keyID)
		return err
	}
	require.NoError(t, open(behind, r.a.ID))

	rotated := newBox(t, 2, 1)
	r.runs(t, r.keys(t, rotated), rotated)
	a, b := r.dump(t, r.a.ID), r.dump(t, r.b.ID)
	require.NoError(t, open(behind, r.a.ID))
	require.ErrorIs(t, open(behind, r.b.ID), secretbox.ErrUnknownKey)
	_, _, err := behind.Seal(t.Context(), r.b.ID, []byte("new"))
	require.ErrorIs(t, err, secretbox.ErrUnknownKey)
	_, err = Reseal(t.Context(), r.pool, behind, r.b.ID)
	require.ErrorIs(t, err, errOrgKey)
	assert.Equal(t, a, r.dump(t, r.a.ID))
	assert.Equal(t, b, r.dump(t, r.b.ID))

	r.requireMoved(t, r.keys(t, rotated), r.a)
	r.requireMoved(t, r.keys(t, rotated), r.b)
}
