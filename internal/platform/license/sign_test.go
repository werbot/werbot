package license_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/license"
)

// fakeSigner reports pub as its key and answers Sign with sig(msg).
type fakeSigner struct {
	pub crypto.PublicKey
	sig func(msg []byte) ([]byte, error)
}

func (f fakeSigner) Public() crypto.PublicKey { return f.pub }

func (f fakeSigner) Sign(_ io.Reader, msg []byte, _ crypto.SignerOpts) ([]byte, error) {
	return f.sig(msg)
}

// TestSignWithSigner: an ed25519.PrivateKey used as a crypto.Signer yields
// the same token as before (Ed25519 is deterministic), and the token
// verifies over exactly the marshalled payload.
func TestSignWithSigner(t *testing.T) {
	pub, priv := newKey(t)
	p := payload()
	var s crypto.Signer = priv
	tok, err := license.Sign(p, s)
	require.NoError(t, err)

	want, err := json.Marshal(p)
	require.NoError(t, err)
	assert.Equal(t, token(want, ed25519.Sign(priv, want)), tok)

	got, raw, sig, err := license.Parse(tok)
	require.NoError(t, err)
	assert.Equal(t, want, raw, "the signed bytes are the marshalled payload")
	assert.Equal(t, p.ID, got.ID)
	require.NoError(t, license.Verify(got, raw, sig, map[string]ed25519.PublicKey{"k1": pub}, installID))
}

func TestSignRejectsNonEd25519(t *testing.T) {
	_, priv := newKey(t)
	_, err := license.Sign(payload(), priv)
	require.NoError(t, err, "positive control: an Ed25519 signer signs")

	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	short := fakeSigner{pub: ed25519.PublicKey(make([]byte, 16)), sig: func(msg []byte) ([]byte, error) {
		return ed25519.Sign(priv, msg), nil
	}}
	for name, s := range map[string]crypto.Signer{"ecdsa P-256": ec, "short ed25519 public key": short} {
		t.Run(name, func(t *testing.T) {
			tok, err := license.Sign(payload(), s)
			require.EqualError(t, err, "license: signer is not ed25519")
			assert.Empty(t, tok)
		})
	}
}

func TestSignDetectsBadSigner(t *testing.T) {
	pub, priv := newKey(t)
	_, other := newKey(t)
	signer := func(sig func(msg []byte) ([]byte, error)) crypto.Signer {
		return fakeSigner{pub: pub, sig: sig}
	}
	honest := signer(func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil })
	_, err := license.Sign(payload(), honest)
	require.NoError(t, err, "positive control: a signer that signs with its own key")

	for name, s := range map[string]crypto.Signer{
		"63 bytes":                signer(func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg)[:63], nil }),
		"64 bytes of another key": signer(func(msg []byte) ([]byte, error) { return ed25519.Sign(other, msg), nil }),
	} {
		t.Run(name, func(t *testing.T) {
			tok, err := license.Sign(payload(), s)
			require.EqualError(t, err, "license: signer returned an invalid signature")
			assert.Empty(t, tok)
		})
	}

	failed := errors.New("kms: access denied")
	tok, err := license.Sign(payload(), signer(func([]byte) ([]byte, error) { return nil, failed }))
	require.ErrorIs(t, err, failed, "a signer error reaches the caller")
	assert.Empty(t, tok)
}

// TestSignSize: Sign refuses a token Parse would refuse. The largest token
// that fits is MaxTokenBytes-1 (see TestParseSize); one more payload byte
// passes the bound.
func TestSignSize(t *testing.T) {
	_, priv := newKey(t)
	p, _, _, err := license.Parse(sized(t, priv, license.MaxTokenBytes-1))
	require.NoError(t, err)
	tok, err := license.Sign(p, priv)
	require.NoError(t, err, "positive control: the largest token signs")
	require.Len(t, tok, license.MaxTokenBytes-1)

	p.Customer += "c"
	tok, err = license.Sign(p, priv)
	require.ErrorIs(t, err, license.ErrMalformed)
	assert.Empty(t, tok)
}

// TestSignNilSigner: no signer answers like a bad key, as before crypto.Signer.
func TestSignNilSigner(t *testing.T) {
	_, priv := newKey(t)
	_, err := license.Sign(payload(), priv)
	require.NoError(t, err, "positive control: a real key signs")
	tok, err := license.Sign(payload(), nil)
	require.EqualError(t, err, "license: bad private key")
	assert.Empty(t, tok)
}
