package inventory_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestEnrollRequiresHostKeySignature: Enroll takes only a signature of this
// very request by the host key itself (Ruling T5-a); any other refusal spends
// no token use and writes nothing.
func TestEnrollRequiresHostKeySignature(t *testing.T) {
	e := setupHosts(t)
	tok, raw := e.joinToken(t, nil, 0)
	_, otherRaw := e.joinToken(t, nil, 0)
	s, other := newSigner(t), newSigner(t)
	in := enrollIn(raw, s.PublicKey(), "web-1")
	signedOver := func(change func(*inventory.EnrollInput)) []byte {
		c := in
		c.Principals = append([]string(nil), in.Principals...)
		change(&c)
		return signEnroll(t, s, c)
	}
	for name, sig := range map[string][]byte{
		"unsigned":         nil,
		"garbage":          []byte("not a signature"),
		"another key":      signEnroll(t, other, in),
		"other principals": signedOver(func(c *inventory.EnrollInput) { c.Principals = append(c.Principals, "web-2") }),
		"other hostname":   signedOver(func(c *inventory.EnrollInput) { c.Hostname = "web-2.example" }),
		"other token":      signedOver(func(c *inventory.EnrollInput) { c.Token = otherRaw }),
	} {
		in.Signature = sig
		_, err := e.hosts.Enroll(context.Background(), in)
		require.ErrorIs(t, err, inventory.ErrInvalidHostSignature, name)
		assert.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
		assert.Equal(t, "invalid host key signature: permission denied", err.Error(), name)
	}
	assert.Equal(t, 0, e.uses(t, tok.ID))
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM ssh_host"))
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.enroll'"))

	in.Signature = signEnroll(t, s, in)
	_, err := e.hosts.Enroll(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, 1, e.uses(t, tok.ID))
}

// TestEnrollRejectsControlChars: hostname and principals refuse NUL and
// other control characters, so they cannot shift the signed payload's fields.
func TestEnrollRejectsControlChars(t *testing.T) {
	e := setupHosts(t)
	_, raw := e.joinToken(t, nil, 0)
	for name, in := range map[string]inventory.EnrollInput{
		"principal NUL": enrollIn(raw, hostKey(t), "web\x00-1"),
		"principal DEL": enrollIn(raw, hostKey(t), "web\x7f"),
		"hostname NUL":  {Token: raw, Hostname: "web\x001", Principals: []string{"web-1"}, HostKey: hostKey(t), IP: clientIP},
		"hostname ESC":  {Token: raw, Hostname: "web\x1b1", Principals: []string{"web-1"}, HostKey: hostKey(t), IP: clientIP},
	} {
		_, err := e.enroll(t, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
}
