package orgkey_test

import (
	"bytes"
	"context"
	"crypto/cipher"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

func installKey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func newBox(t testing.TB, current byte, previous ...byte) *secretbox.Box {
	t.Helper()
	var old [][]byte
	for _, b := range previous {
		old = append(old, installKey(b))
	}
	box, err := secretbox.New(installKey(current), old)
	require.NoError(t, err)
	return box
}

// rig is a database with two organizations.
type rig struct {
	pool, sys *pgxpool.Pool
	box       *secretbox.Box
	a, b      uuid.UUID
}

func newRig(t testing.TB) *rig {
	t.Helper()
	pool, _ := dbtest.New(t)
	return &rig{pool: pool, sys: dbtest.SystemPool(t, pool), box: newBox(t, 1), a: dbtest.Org(t, pool), b: dbtest.Org(t, pool)}
}

// replica returns Keys with nothing cached, as another server has them.
func (r *rig) replica(t testing.TB, box *secretbox.Box) *orgkey.Keys {
	t.Helper()
	k, err := orgkey.New(t.Context(), r.pool, box)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	return k
}

// row is the stored key of org as text, "" without one.
func (r *rig) row(t testing.TB, org uuid.UUID) (row string) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT coalesce((SELECT org_key::text FROM org_key WHERE org_id = $1), '')", org).Scan(&row))
	return row
}

func (r *rig) exec(t testing.TB, sql string, args ...any) {
	t.Helper()
	tag, err := r.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

func (r *rig) deleteKey(t testing.TB, org uuid.UUID) {
	t.Helper()
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", org)
}

type sealed struct {
	ct    []byte
	keyID string
}

func seal(t testing.TB, k *orgkey.Keys, org uuid.UUID, plain string) sealed {
	t.Helper()
	ct, keyID, err := k.Seal(t.Context(), org, []byte(plain))
	require.NoError(t, err)
	return sealed{ct, keyID}
}

func opens(t testing.TB, k *orgkey.Keys, org uuid.UUID, v sealed, want string) {
	t.Helper()
	got, err := k.Open(t.Context(), org, v.ct, v.keyID)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
}

// TestKeysSealOpen: each organization has a key of its own; a value of A opens
// for A on every replica and never for B, not even under the key id of B. The
// stored key is wrapped.
func TestKeysSealOpen(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	ofA, ofB := seal(t, k, r.a, "secret of A"), seal(t, k, r.b, "secret of B")
	assert.Regexp(t, `^org:[0-9a-f]{8}$`, ofA.keyID)
	assert.NotEqual(t, ofA.keyID, ofB.keyID)
	assert.NotContains(t, string(ofA.ct), "secret of A")
	for _, replica := range []*orgkey.Keys{k, r.replica(t, r.box)} {
		opens(t, replica, r.a, ofA, "secret of A")
		opens(t, replica, r.b, ofB, "secret of B")
		_, err := replica.Open(t.Context(), r.b, ofA.ct, ofA.keyID)
		require.ErrorIs(t, err, secretbox.ErrUnknownKey)
		_, err = replica.Open(t.Context(), r.b, ofA.ct, ofB.keyID)
		require.Error(t, err)
	}
	changed := bytes.Clone(ofA.ct)
	changed[len(changed)-1] ^= 1
	_, err := k.Open(t.Context(), r.a, changed, ofA.keyID)
	require.Error(t, err)

	secret := r.secret(t, r.box, r.a)
	assert.NotContains(t, r.row(t, r.a), hex.EncodeToString(secret))
	assert.NotEqual(t, secret, r.secret(t, r.box, r.b))
}

// secret unwraps the stored key of org without orgkey: org_id || 32 bytes
// sealed with the installation key.
func (r *rig) secret(t testing.TB, box *secretbox.Box, org uuid.UUID) []byte {
	t.Helper()
	var wrapped []byte
	var keyID string
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT wrapped, wrap_key_id FROM org_key WHERE org_id = $1", org).Scan(&wrapped, &keyID))
	plain, err := box.Open(wrapped, keyID)
	require.NoError(t, err)
	secret, ok := bytes.CutPrefix(plain, org[:])
	require.True(t, ok)
	require.Len(t, secret, 32)
	return secret
}

// TestKeysOpenLegacy: a value of an installation key opens, for organizations
// with and without a key, and makes no key.
func TestKeysOpenLegacy(t *testing.T) {
	r := newRig(t)
	previous, _ := secretbox.New(installKey(9), nil)
	k := r.replica(t, newBox(t, 1, 9))
	for _, box := range []*secretbox.Box{r.box, previous} {
		ct, keyID, err := box.Seal([]byte("old"))
		require.NoError(t, err)
		opens(t, k, r.a, sealed{ct, keyID}, "old")
	}
	_, err := k.Open(t.Context(), r.a, []byte("x"), "00000000")
	require.ErrorIs(t, err, secretbox.ErrUnknownKey)
	assert.Empty(t, r.row(t, r.a))
	seal(t, k, r.a, "x")
	assert.NotEmpty(t, r.row(t, r.a), "control: Seal makes one")
}

func sealWith(a cipher.AEAD, plain string, aad []byte) []byte {
	return a.Seal(nil, nil, []byte(plain), aad) //nolint:gosec // G407: the AEAD makes its own random nonce
}

// TestKeysAEAD: what the AEAD of a purpose, an id and an organization sealed
// opens only with the same three; a reader on another replica gets the same
// key. The AEAD makes a new nonce for every message.
func TestKeysAEAD(t *testing.T) {
	r := newRig(t)
	k, reader := r.replica(t, r.box), r.replica(t, r.box)
	id, aad := uuid.New(), []byte("position")
	w, keyID, err := k.AEAD(t.Context(), r.a, orgkey.PurposeRecording, id)
	require.NoError(t, err)
	ct := sealWith(w, "chunk", aad)
	assert.Len(t, ct, 12+len("chunk")+16)
	assert.NotEqual(t, ct[:12], sealWith(w, "chunk", aad)[:12])
	assert.Equal(t, seal(t, k, r.a, "by Seal").keyID, keyID)
	seal(t, k, r.b, "gives B a key")

	open := func(org uuid.UUID, purpose string, id uuid.UUID, aad []byte) ([]byte, error) {
		t.Helper()
		a, gotID, err := reader.OpenAEAD(t.Context(), org, purpose, id)
		require.NoError(t, err)
		assert.Equal(t, org == r.a, gotID == keyID, "the id names the key of the organization")
		return a.Open(nil, nil, ct, aad)
	}
	got, err := open(r.a, orgkey.PurposeRecording, id, aad)
	require.NoError(t, err)
	assert.Equal(t, "chunk", string(got))
	for name, try := range map[string]func() ([]byte, error){
		"purpose":         func() ([]byte, error) { return open(r.a, orgkey.PurposeExport, id, aad) },
		"id":              func() ([]byte, error) { return open(r.a, orgkey.PurposeRecording, uuid.New(), aad) },
		"organization":    func() ([]byte, error) { return open(r.b, orgkey.PurposeRecording, id, aad) },
		"associated data": func() ([]byte, error) { return open(r.a, orgkey.PurposeRecording, id, nil) },
	} {
		_, err := try()
		require.Error(t, err, name)
	}
}

// TestKeysRewrapLeavesNewerRow: a row that changed between the read and the
// update of Rewrap stays as it is, also under the same installation key.
func TestKeysRewrapLeavesNewerRow(t *testing.T) {
	r := newRig(t)
	seal(t, r.replica(t, r.box), r.a, "pw")
	newer, keyID, err := r.box.Seal(append(r.a[:], installKey(5)...))
	require.NoError(t, err)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "UPDATE org_key SET wrapped = $2 WHERE org_id = $1 AND wrap_key_id = $3", r.a, newer, keyID)
	require.NoError(t, err)

	k := r.replica(t, newBox(t, 2, 1))
	type result struct {
		changed bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		changed, err := k.Rewrap(t.Context(), r.a)
		done <- result{changed, err}
	}()
	r.waiting(t)
	require.NoError(t, tx.Commit(t.Context()))
	assert.Equal(t, result{}, <-done)
	assert.Equal(t, installKey(5), r.secret(t, r.box, r.a))
	changed, err := k.Rewrap(t.Context(), r.a)
	require.NoError(t, err)
	assert.True(t, changed, "control: the next one wraps the newer key")
	assert.Equal(t, installKey(5), r.secret(t, newBox(t, 2), r.a))
}

// TestKeysRewrap: after a change of the installation key the stored key is
// wrapped with the new one and stays the same key; nothing is made for an
// organization without a key and the key of B is left alone.
func TestKeysRewrap(t *testing.T) {
	r := newRig(t)
	old := r.replica(t, r.box)
	value := seal(t, old, r.a, "pw")
	seal(t, old, r.b, "pw")
	secret, beforeA, beforeB := r.secret(t, r.box, r.a), r.row(t, r.a), r.row(t, r.b)

	changed, err := old.Rewrap(t.Context(), r.a)
	require.NoError(t, err)
	assert.False(t, changed, "already the current key")
	_, err = r.replica(t, newBox(t, 2)).Rewrap(t.Context(), r.a)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey, "the previous installation key is not configured")
	assert.Equal(t, beforeA, r.row(t, r.a))

	both := r.replica(t, newBox(t, 2, 1))
	opens(t, both, r.a, value, "pw")
	for _, want := range []bool{true, false} {
		changed, err = both.Rewrap(t.Context(), r.a)
		require.NoError(t, err)
		assert.Equal(t, want, changed)
	}
	assert.Equal(t, secret, r.secret(t, newBox(t, 2), r.a))
	opens(t, r.replica(t, newBox(t, 2)), r.a, value, "pw")
	assert.Equal(t, beforeB, r.row(t, r.b))

	none := dbtest.Org(t, r.pool)
	changed, err = both.Rewrap(t.Context(), none)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Empty(t, r.row(t, none))
}

// TestKeysCheck: Check answers whether the key can be used, as Open would, and
// makes none.
func TestKeysCheck(t *testing.T) {
	r := newRig(t)
	require.ErrorIs(t, r.replica(t, r.box).Check(t.Context(), r.a), orgkey.ErrNoKey)
	assert.Empty(t, r.row(t, r.a))
	seal(t, r.replica(t, r.box), r.a, "x")
	seal(t, r.replica(t, r.box), r.b, "x")
	k := r.replica(t, r.box)
	require.NoError(t, k.Check(t.Context(), r.a))
	require.ErrorIs(t, r.replica(t, newBox(t, 9)).Check(t.Context(), r.a), secretbox.ErrUnknownKey)
	r.deleteKey(t, r.a)
	k.Forget(r.a)
	require.ErrorIs(t, k.Check(t.Context(), r.a), orgkey.ErrNoKey)
	assert.Empty(t, r.row(t, r.a))
	require.NoError(t, k.Check(t.Context(), r.b))
}
