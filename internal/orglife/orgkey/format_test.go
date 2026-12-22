package orgkey_test

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// The example was computed outside Go (Node's crypto), so it checks the format
// and not only that both directions agree. The installation key is 32 bytes 01,
// the organization key the bytes a0 to bf. Values of customers have this format
// for good: when this test fails, change the code and never the example.
const (
	exampleOrg       = "0190a8e2-7c3b-7def-8123-456789abcdef"
	exampleID        = "0190a8e2-8d4c-7aaa-9bcd-ef0123456789"
	exampleWrapped   = "020202020202020202020202064661ab366cbc1252eff9afd50c0f5d0214734c4f142bd6752e4a50d456dad0c7ceac84d9da1558ff97e852239ae2c4aed0580e21f6eda48dfa9c22acd2b2f4"
	exampleWrapKeyID = "72cd6e84"
	exampleKeyID     = "org:00e98867"
	exampleValue     = "0303030303030303030303036871422aae1e18b0e798ab283d21d5eb3b5e859732301bf208"
	exampleRecording = "0404040404040404040404044491b2ca8a6a62377be19471b3785bdffb2f1bb2f61638"
	exampleExport    = "050505050505050505050505e3cbc128a3ff1ff7f1bdd6edaf7bbcf04dd75bbdd093c29e93"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// TestKeysFormat opens stored examples: the wrapped key, a value, a chunk of a
// recording and a segment of an export. What is written has the same format:
// the key id, and the wrapped key after Rewrap.
func TestKeysFormat(t *testing.T) {
	r := newRig(t)
	org, id := uuid.MustParse(exampleOrg), uuid.MustParse(exampleID)
	r.exec(t, "INSERT INTO organization (id, name) VALUES ($1, 'example')", org)
	r.exec(t, "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3)", org, unhex(t, exampleWrapped), exampleWrapKeyID)

	k := r.replica(t, r.box)
	opens(t, k, org, sealed{unhex(t, exampleValue), exampleKeyID}, "swordfish")
	written := seal(t, k, org, "swordfish")
	assert.Equal(t, exampleKeyID, written.keyID)

	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = 0xa0 + byte(i)
	}
	plain, err := secretbox.New(secret, nil)
	require.NoError(t, err)
	got, err := plain.Open(written.ct, "00e98867")
	require.NoError(t, err)
	assert.Equal(t, "swordfish", string(got))

	aad := []byte("position")
	for purpose, ex := range map[string]struct{ sealed, plain string }{
		orgkey.PurposeRecording: {exampleRecording, "a chunk"},
		orgkey.PurposeExport:    {exampleExport, "a segment"},
	} {
		a, _, err := k.AEAD(t.Context(), org, purpose, id)
		require.NoError(t, err)
		got, err := a.Open(nil, nil, unhex(t, ex.sealed), aad)
		require.NoError(t, err, purpose)
		assert.Equal(t, ex.plain, string(got))

		derived, err := hkdf.Key(sha256.New, secret, nil, "werbot/"+purpose+"/v1/"+exampleID, 32)
		require.NoError(t, err)
		block, err := aes.NewCipher(derived)
		require.NoError(t, err)
		gcm, err := cipher.NewGCM(block)
		require.NoError(t, err)
		written := sealWith(a, ex.plain, aad)
		got, err = gcm.Open(nil, written[:12], written[12:], aad)
		require.NoError(t, err, "nonce(12) || sealed")
		assert.Equal(t, ex.plain, string(got))
		assertNoSecret(t, fmt.Sprintf("%v %+v %#v", a, a, a), derived)
	}

	renewed := newBox(t, 2, 1)
	changed, err := r.replica(t, renewed).Rewrap(t.Context(), org)
	require.NoError(t, err)
	require.True(t, changed)
	assert.True(t, bytes.Equal(secret, r.secret(t, renewed, org)))
}
