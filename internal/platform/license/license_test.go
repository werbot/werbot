package license_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/license"
)

const installID = "0190c3f2-7a6b-7c3d-8e9f-0a1b2c3d4e5f"

var enc = base64.RawURLEncoding

func newKey(t testing.TB) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return pub, priv
}

func payload() license.Payload {
	issued := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	return license.Payload{
		V: 1, ID: "lic-1", KID: "k1", Customer: "Acme", Aud: installID,
		IssuedAt: issued, ExpiresAt: issued.AddDate(1, 0, 0),
		Features: []string{"saml", "ldap"},
		Limits:   license.Limits{ActiveUsers: 50, ActiveAgents: 0},
	}
}

func sign(t testing.TB, p license.Payload, priv ed25519.PrivateKey) string {
	t.Helper()
	tok, err := license.Sign(p, priv)
	require.NoError(t, err)
	return tok
}

// fields returns the payload of p as a generic JSON object to edit.
func fields(t *testing.T, p license.Payload) map[string]any {
	t.Helper()
	b, err := json.Marshal(p)
	require.NoError(t, err)
	m := map[string]any{}
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// token joins a raw payload and a signature the way Sign does.
func token(payload, sig []byte) string {
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(sig)
}

// edited returns a token whose payload is p with edit applied and whose
// signature is 64 arbitrary bytes: Parse checks shape, not the signature.
func edited(t *testing.T, edit func(m map[string]any)) string {
	t.Helper()
	m := fields(t, payload())
	edit(m)
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return token(b, make([]byte, ed25519.SignatureSize))
}

func TestParse(t *testing.T) {
	_, priv := newKey(t)
	p := payload()
	tok := sign(t, p, priv)

	got, raw, sig, err := license.Parse(" \n" + tok + "\n")
	require.NoError(t, err)
	assert.Equal(t, p, got)
	want, err := enc.DecodeString(strings.Split(tok, ".")[0])
	require.NoError(t, err)
	assert.Equal(t, want, raw, "payload must be the original bytes")
	assert.Len(t, sig, ed25519.SignatureSize)

	future := edited(t, func(m map[string]any) { m["features"] = []string{"saml", "not_yet_known_feature"} })
	_, _, _, err = license.Parse(future)
	require.NoError(t, err, "unknown feature keys are allowed")

	many := make([]string, 65)
	for i := range many {
		many[i] = fmt.Sprintf("f%d", i)
	}
	rawOK, err := json.Marshal(p)
	require.NoError(t, err)
	malformed := map[string]string{
		"empty":            "",
		"three parts":      "a.b.c",
		"no dot":           enc.EncodeToString(rawOK),
		"bad base64":       "!!.x",
		"short signature":  token(rawOK, make([]byte, ed25519.SignatureSize-1)),
		"not json":         token([]byte("not json"), make([]byte, ed25519.SignatureSize)),
		"trailing data":    token(append(append([]byte{}, rawOK...), rawOK...), make([]byte, ed25519.SignatureSize)),
		"version 2":        edited(t, func(m map[string]any) { m["v"] = 2 }),
		"extra field":      edited(t, func(m map[string]any) { m["extra"] = true }),
		"extra limit":      edited(t, func(m map[string]any) { m["limits"] = map[string]any{"active_users": 1, "seats": 2} }),
		"empty id":         edited(t, func(m map[string]any) { m["id"] = "" }),
		"long id":          edited(t, func(m map[string]any) { m["id"] = strings.Repeat("i", 129) }),
		"empty kid":        edited(t, func(m map[string]any) { m["kid"] = "" }),
		"empty aud":        edited(t, func(m map[string]any) { m["aud"] = "" }),
		"expires at issue": edited(t, func(m map[string]any) { m["expires_at"] = m["issued_at"] }),
		"upper feature":    edited(t, func(m map[string]any) { m["features"] = []string{"SAML"} }),
		"65 features":      edited(t, func(m map[string]any) { m["features"] = many }),
		"long feature":     edited(t, func(m map[string]any) { m["features"] = []string{"f" + strings.Repeat("x", 64)} }),
		"negative users":   edited(t, func(m map[string]any) { m["limits"] = map[string]any{"active_users": -1, "active_agents": 0} }),
		"negative agents":  edited(t, func(m map[string]any) { m["limits"] = map[string]any{"active_users": 0, "active_agents": -1} }),
	}
	for name, tok := range malformed {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := license.Parse(tok)
			if !assert.ErrorIs(t, err, license.ErrMalformed) {
				return
			}
			assert.Equal(t, "license: malformed", err.Error())
		})
	}
}

// sized returns a signed token of exactly n bytes, grown through Customer.
// It signs without Sign, which refuses tokens over MaxTokenBytes.
func sized(t *testing.T, priv ed25519.PrivateKey, n int) string {
	t.Helper()
	p := payload()
	base := len(sign(t, p, priv))
	for c := max(0, (n-base)*3/4-4); ; c++ {
		p.Customer = strings.Repeat("c", c)
		b, err := json.Marshal(p)
		require.NoError(t, err)
		tok := token(b, ed25519.Sign(priv, b))
		if len(tok) >= n {
			require.Len(t, tok, n, "no token of this length")
			return tok
		}
	}
}

// TestParseSize: the size bound applies to the trimmed token. A token with a
// 64-byte signature is never MaxTokenBytes long (unpadded base64 lengths skip
// 4k+1), so the largest one that fits is MaxTokenBytes-1.
func TestParseSize(t *testing.T) {
	_, priv := newKey(t)
	fits := sized(t, priv, license.MaxTokenBytes-1)
	_, _, _, err := license.Parse("  " + fits + "  \n")
	require.NoError(t, err, "positive control: the largest token fits after trimming")

	_, _, _, err = license.Parse(sized(t, priv, license.MaxTokenBytes+1))
	assert.ErrorIs(t, err, license.ErrMalformed, "a well-formed token over the bound")
}

func TestSignBadKey(t *testing.T) {
	_, priv := newKey(t)
	_, err := license.Sign(payload(), priv[:16])
	assert.Error(t, err)
}

func TestParseLimits(t *testing.T) {
	_, priv := newKey(t)
	p := payload()
	p.Features = make([]string, 64)
	for i := range p.Features {
		p.Features[i] = fmt.Sprintf("f_%d", i)
	}
	p.Features[0] = "f" + strings.Repeat("x", 63) // 64 bytes, the longest key
	p.ID = strings.Repeat("i", 128)
	_, _, _, err := license.Parse(sign(t, p, priv))
	require.NoError(t, err, "64 features and a 128-byte id are within limits")
}

func TestVerify(t *testing.T) {
	pub, priv := newKey(t)
	otherPub, otherPriv := newKey(t)
	keys := map[string]ed25519.PublicKey{"k1": pub, "k2": otherPub}

	parse := func(tok string) (license.Payload, []byte, []byte) {
		p, raw, sig, err := license.Parse(tok)
		require.NoError(t, err)
		return p, raw, sig
	}

	p, raw, sig := parse(sign(t, payload(), priv))
	require.NoError(t, license.Verify(p, raw, sig, keys, installID), "positive control")

	other := payload()
	other.KID = "other"
	po, rawo, sigo := parse(sign(t, other, priv))
	assert.Equal(t, license.ErrUnknownKey, license.Verify(po, rawo, sigo, keys, installID))
	assert.Equal(t, license.ErrUnknownKey, license.Verify(p, raw, sig, nil, installID), "no keys trust nothing")
	short := map[string]ed25519.PublicKey{"k1": pub[:16]}
	assert.Equal(t, license.ErrUnknownKey, license.Verify(p, raw, sig, short, installID), "a malformed key trusts nothing")

	flipped := append([]byte{}, raw...)
	flipped[len(flipped)/2] ^= 1
	assert.Equal(t, license.ErrBadSignature, license.Verify(p, flipped, sig, keys, installID))

	pk, rawk, sigk := parse(sign(t, payload(), otherPriv)) // kid k1, signed by the k2 key
	assert.Equal(t, license.ErrBadSignature, license.Verify(pk, rawk, sigk, keys, installID))

	assert.Equal(t, license.ErrWrongInstallation, license.Verify(p, raw, sig, keys, "11111111-1111-1111-1111-111111111111"))
	assert.Equal(t, "license: wrong installation", license.ErrWrongInstallation.Error())
	assert.Equal(t, "license: unknown key", license.ErrUnknownKey.Error())
	assert.Equal(t, "license: bad signature", license.ErrBadSignature.Error())
	assert.Equal(t, "license: expired", license.ErrExpired.Error())
}

// TestVerifyRawBytes: the signature covers the issued bytes, not the decoded
// fields, so the same JSON written differently does not verify.
func TestVerifyRawBytes(t *testing.T) {
	pub, priv := newKey(t)
	keys := map[string]ed25519.PublicKey{"k1": pub}
	p, raw, sig, err := license.Parse(sign(t, payload(), priv))
	require.NoError(t, err)
	require.NoError(t, license.Verify(p, raw, sig, keys, installID), "positive control")

	reordered, err := json.MarshalIndent(fields(t, p), "", "  ") // sorted keys, new whitespace
	require.NoError(t, err)
	require.NotEqual(t, raw, reordered)
	p2, raw2, sig2, err := license.Parse(token(reordered, sig))
	require.NoError(t, err)
	assert.Equal(t, p, p2, "same fields")
	assert.Equal(t, license.ErrBadSignature, license.Verify(p2, raw2, sig2, keys, installID))
}

func TestStateAt(t *testing.T) {
	assert.Equal(t, license.State{Status: license.StatusNone}, license.StateAt(nil, time.Now()))

	e := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	p := payload()
	p.ExpiresAt = e
	cases := []struct {
		at   time.Time
		want license.Status
	}{
		{e.Add(-license.WarnBefore - time.Nanosecond), license.StatusValid},
		{e.Add(-license.WarnBefore), license.StatusWarning},
		{e.Add(-time.Nanosecond), license.StatusWarning},
		{e, license.StatusGrace},
		{e.Add(license.Grace - time.Nanosecond), license.StatusGrace},
		{e.Add(license.Grace), license.StatusExpired},
	}
	for _, c := range cases {
		s := license.StateAt(&p, c.at)
		assert.Equal(t, c.want, s.Status, c.at.String())
		assert.Equal(t, p, s.Payload, "payload kept")
	}
	assert.Equal(t, 30*24*time.Hour, license.WarnBefore)
	assert.Equal(t, 14*24*time.Hour, license.Grace)
}

func TestGrant(t *testing.T) {
	p := payload()
	p.Features = []string{"saml"}
	grant := func(s license.Status, f string) [2]bool {
		e, c := license.State{Status: s, Payload: p}.Grant(f)
		return [2]bool{e, c}
	}
	assert.Equal(t, [2]bool{false, false}, grant(license.StatusNone, "saml"))
	e, c := license.StateAt(nil, time.Now()).Grant("saml")
	assert.Equal(t, [2]bool{false, false}, [2]bool{e, c}, "no license")
	assert.Equal(t, [2]bool{true, true}, grant(license.StatusValid, "saml"))
	assert.Equal(t, [2]bool{false, false}, grant(license.StatusValid, "ldap"))
	assert.Equal(t, [2]bool{true, true}, grant(license.StatusWarning, "saml"))
	assert.Equal(t, [2]bool{true, true}, grant(license.StatusGrace, "saml"))
	assert.Equal(t, [2]bool{true, false}, grant(license.StatusExpired, "saml"))
	assert.Equal(t, [2]bool{false, false}, grant(license.StatusExpired, "ldap"))
}

// TestIssuerKeys: every production issuer key is a 32-byte Ed25519 public
// key under a plain kid, and no test key ships. Zero keys is valid until the
// owner hands over the production key.
func TestIssuerKeys(t *testing.T) {
	kid := regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	for k, pub := range license.IssuerKeys {
		assert.Regexp(t, kid, k)
		assert.Len(t, pub, ed25519.PublicKeySize, k)
		assert.NotContains(t, k, "test")
	}
}
