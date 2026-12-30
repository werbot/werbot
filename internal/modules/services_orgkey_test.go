package modules

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// orgKeyHost is a Host with organization keys over two organizations, and the
// count of stored keys of one of them.
func orgKeyHost(t *testing.T) (h sdk.Host, a, b uuid.UUID, stored func(uuid.UUID) int) {
	t.Helper()
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	box := newTestBox(t)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	h = keepHost(t, Config{Pool: pool, Box: box, Keys: keys}, sdk.Module{Name: "t"})
	stored = func(org uuid.UUID) (n int) {
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM org_key WHERE org_id = $1", org).Scan(&n))
		return n
	}
	return h, dbtest.Seed(t, pool).OrgID, dbtest.NewTenant(t, pool, "b").ID, stored
}

func TestHostSealOrg(t *testing.T) {
	h, a, b, stored := orgKeyHost(t)
	ctx := t.Context()

	// A value of the installation key is read, and reading creates no key.
	old, oldID, err := h.Seal([]byte("installation"))
	require.NoError(t, err)
	got, err := h.OpenOrg(ctx, a, old, oldID)
	require.NoError(t, err)
	assert.Equal(t, "installation", string(got))
	_, err = h.OpenOrg(ctx, a, old, orgkey.KeyIDPrefix+"00000000")
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Zero(t, stored(a), "OpenOrg creates no key")

	ct, keyID, err := h.SealOrg(ctx, a, []byte("secret"))
	require.NoError(t, err)
	assert.Contains(t, keyID, orgkey.KeyIDPrefix)
	assert.NotContains(t, string(ct), "secret")
	got, err = h.OpenOrg(ctx, a, ct, keyID)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(got))
	assert.Equal(t, 1, stored(a))
	assert.Zero(t, stored(b))

	// B opens nothing of A: without a key and with one of its own.
	plain, err := h.OpenOrg(ctx, b, ct, keyID)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Nil(t, plain)
	assert.Zero(t, stored(b))
	ctB, idB, err := h.SealOrg(ctx, b, []byte("of b"))
	require.NoError(t, err)
	got, err = h.OpenOrg(ctx, b, ctB, idB)
	require.NoError(t, err)
	assert.Equal(t, "of b", string(got))
	assert.NotEqual(t, keyID, idB)
	plain, err = h.OpenOrg(ctx, b, ct, keyID)
	require.Error(t, err)
	assert.Nil(t, plain)

	// Host.Open stays the installation key: it cannot open a value of SealOrg.
	_, err = h.Open(ct, keyID)
	require.Error(t, err)
	assert.Equal(t, 1, stored(a))
	assert.Equal(t, 1, stored(b))
}

func TestHostSealOrgRejectsForeignOrg(t *testing.T) {
	h, a, b, stored := orgKeyHost(t)
	subject := principal.With(t.Context(), principal.Principal{OrgID: a})
	job := h.WithOrg(t.Context(), a)
	subjectAJobB := h.WithOrg(subject, b)
	ct, keyID, err := h.SealOrg(t.Context(), b, []byte("of b"))
	require.NoError(t, err, "no organization in the context: the argument names it")
	// A value of the installation key opens for any organization: only the
	// check of the context stands between a caller of a and a value of b.
	old, oldID, err := h.Seal([]byte("stored for b"))
	require.NoError(t, err)

	for name, ctx := range map[string]context.Context{"subject of a": subject, "job of a": job} {
		t.Run(name, func(t *testing.T) {
			own, ownID, err := h.SealOrg(ctx, a, []byte("own"))
			require.NoError(t, err, "positive control")
			_, err = h.OpenOrg(ctx, a, own, ownID)
			require.NoError(t, err, "positive control")

			sealed, id, err := h.SealOrg(ctx, b, []byte("x"))
			require.EqualError(t, err, "sdk: organization mismatch")
			assert.Nil(t, sealed)
			assert.Empty(t, id)
			plain, err := h.OpenOrg(ctx, b, ct, keyID)
			require.EqualError(t, err, "sdk: organization mismatch")
			assert.Nil(t, plain)

			got, err := h.OpenOrg(ctx, a, old, oldID)
			require.NoError(t, err, "positive control: the value of the installation key")
			assert.Equal(t, "stored for b", string(got))
			plain, err = h.OpenOrg(ctx, b, old, oldID)
			require.EqualError(t, err, "sdk: organization mismatch")
			assert.Nil(t, plain)
		})
	}
	// The subject and the job disagree: neither organization is served.
	for _, org := range []uuid.UUID{a, b} {
		_, _, err = h.SealOrg(subjectAJobB, org, []byte("x"))
		require.EqualError(t, err, "sdk: organization mismatch")
	}
	// A principal without an organization is a caller of none, not no caller.
	nobody := principal.With(t.Context(), principal.Principal{UserID: uuid.New()})
	for _, org := range []uuid.UUID{a, b} {
		sealed, _, err := h.SealOrg(nobody, org, []byte("x"))
		require.EqualError(t, err, "sdk: organization mismatch")
		assert.Nil(t, sealed)
		plain, err := h.OpenOrg(nobody, org, old, oldID)
		require.EqualError(t, err, "sdk: organization mismatch")
		assert.Nil(t, plain)
	}
	assert.Equal(t, 1, stored(b))
}

func TestHostSealOrgUnavailable(t *testing.T) {
	h, a, b, stored := orgKeyHost(t)
	ctx := t.Context()
	old, oldID, err := h.Seal([]byte("installation"))
	require.NoError(t, err)
	_, err = h.OpenOrg(ctx, a, old, oldID)
	require.NoError(t, err, "positive control")

	sealed, _, err := h.SealOrg(ctx, uuid.Nil, []byte("x"))
	require.ErrorIs(t, err, dbx.ErrNoOrg)
	assert.Nil(t, sealed)
	plain, err := h.OpenOrg(ctx, uuid.Nil, old, oldID)
	require.ErrorIs(t, err, dbx.ErrNoOrg, "not even a value of the installation key")
	assert.Nil(t, plain)

	without := keepHost(t, Config{Box: newTestBox(t)}, sdk.Module{Name: "t"})
	sealed, id, err := without.SealOrg(ctx, a, []byte("x"))
	require.EqualError(t, err, "sdk: organization keys not served")
	assert.Nil(t, sealed, "never the installation key")
	assert.Empty(t, id)
	plain, err = without.OpenOrg(ctx, a, old, oldID)
	require.EqualError(t, err, "sdk: organization keys not served")
	assert.Nil(t, plain)
	assert.Zero(t, stored(a))
	assert.Zero(t, stored(b))
}
