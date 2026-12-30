package orgkey_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestKeysHold: Hold opens with the key that the database of the transaction
// has now, whatever k remembers, and never makes one.
func TestKeysHold(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	held := func(k *orgkey.Keys, org uuid.UUID, v sealed) (plain []byte, err error) {
		err = dbx.InOrg(t.Context(), r.pool, org, uuid.Nil, func(tx pgx.Tx) error {
			open, err := k.Hold(t.Context(), tx, org)
			if err != nil {
				return err
			}
			plain, err = open(v.ct, v.keyID)
			return err
		})
		return plain, err
	}
	_, err := held(k, r.a, sealed{})
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Empty(t, r.row(t, r.a))

	ofA, ofB := seal(t, k, r.a, "pw of A"), seal(t, k, r.b, "pw of B")
	plain, err := held(k, r.a, ofA)
	require.NoError(t, err)
	assert.Equal(t, "pw of A", string(plain))
	_, err = held(k, r.a, ofB)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey, "the key of another organization")

	_, err = r.replica(t, newBox(t, 2, 1)).Rewrap(t.Context(), r.a)
	require.NoError(t, err)
	_, err = held(k, r.a, ofA)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey, "wrapped with a key that k does not have")
	_, err = held(r.replica(t, newBox(t, 2)), r.a, ofA)
	require.NoError(t, err, "wrapped anew it is the same key")

	r.deleteKey(t, r.b)
	seal(t, r.replica(t, r.box), r.b, "x")
	opens(t, k, r.b, ofB, "pw of B")
	_, err = held(k, r.b, ofB)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey, "k remembers a key that is not stored any more")
}

// TestKeysHoldKeepsKey: until the transaction ends the key cannot be deleted;
// a new wrapping of it does not wait.
func TestKeysHoldKeepsKey(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, newBox(t, 2, 1))
	seal(t, r.replica(t, r.box), r.a, "pw")
	deleted := make(chan error, 1)
	require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.a, uuid.Nil, func(tx pgx.Tx) error {
		_, err := k.Hold(t.Context(), tx, r.a)
		require.NoError(t, err)
		changed, err := k.Rewrap(t.Context(), r.a)
		require.NoError(t, err)
		assert.True(t, changed)
		go func() {
			_, err := r.sys.Exec(context.WithoutCancel(t.Context()), "DELETE FROM org_key WHERE org_id = $1", r.a)
			deleted <- err
		}()
		r.waiting(t)
		assert.NotEmpty(t, r.row(t, r.a))
		return nil
	}))
	require.NoError(t, <-deleted)
	assert.Empty(t, r.row(t, r.a), "control")
}
