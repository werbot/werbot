package license_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internal "github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/pkg/werbot/license"
)

const installID = "0190c3f2-7a6b-7c3d-8e9f-0a1b2c3d4e5f"

func payload() license.Payload {
	issued := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	return license.Payload{
		V: 1, ID: "lic-1", KID: "test-kid", Customer: "Acme", Aud: installID,
		IssuedAt: issued, ExpiresAt: issued.AddDate(1, 0, 0),
		Features: []string{"saml"}, Limits: license.Limits{ActiveUsers: 5},
	}
}

// TestFacadeMatchesInternal: a facade token verifies with the internal
// package and the other way round; IssuerKeys returns a copy.
func TestFacadeMatchesInternal(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keys := map[string]ed25519.PublicKey{"test-kid": pub}
	p := payload()

	tok, err := license.Sign(p, priv)
	require.NoError(t, err)
	got, raw, sig, err := internal.Parse(tok)
	require.NoError(t, err)
	require.NoError(t, internal.Verify(got, raw, sig, keys, installID), "facade token, internal check")

	tok, err = internal.Sign(p, priv)
	require.NoError(t, err)
	got, raw, sig, err = license.Parse(tok)
	require.NoError(t, err)
	require.NoError(t, license.Verify(got, raw, sig, keys, installID), "internal token, facade check")
	assert.ErrorIs(t, license.Verify(got, raw, sig, keys, "other"), license.ErrWrongInstallation)
	assert.ErrorIs(t, license.Verify(got, raw, sig, nil, installID), license.ErrUnknownKey)

	now := p.IssuedAt.Add(time.Hour)
	assert.Equal(t, internal.StateAt(&p, now), license.StateAt(&p, now))
	assert.Equal(t, license.Status("valid"), license.StateAt(&p, now).Status)

	copied := license.IssuerKeys()
	assert.Equal(t, len(internal.IssuerKeys), len(copied), "control: the copy holds every key")
	copied["test-kid"] = pub
	assert.NotContains(t, internal.IssuerKeys, "test-kid", "adding to the copy changes no core key")
}

// TestIssuerKeysDeepCopy: editing a key's bytes in the copy leaves the core's
// key as it was. keys.go holds no key (O4), so the test adds a throwaway one.
func TestIssuerKeysDeepCopy(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	want := slices.Clone(pub)
	internal.IssuerKeys["test-kid"] = pub
	t.Cleanup(func() { delete(internal.IssuerKeys, "test-kid") })

	copied := license.IssuerKeys()
	require.Equal(t, want, copied["test-kid"], "control: the copy holds the key")
	copied["test-kid"][0] ^= 0xff
	assert.Equal(t, want, internal.IssuerKeys["test-kid"], "editing the copy's bytes changes no core key")
}

// TestFacadeDeps: of this module the facade links only the internal license
// package, so tools importing it pull in nothing else of the core.
func TestFacadeDeps(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not in PATH")
	}
	out, err := exec.Command(gobin, "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").CombinedOutput() //nolint:gosec // fixed binary and arguments
	require.NoError(t, err, string(out))
	deps := strings.Fields(string(out))
	require.Contains(t, deps, "github.com/werbot/werbot/internal/platform/license", "control: the internal package is listed")
	for _, dep := range deps {
		if strings.HasPrefix(dep, "github.com/werbot/werbot/") {
			assert.Contains(t, []string{
				"github.com/werbot/werbot/internal/platform/license",
				"github.com/werbot/werbot/pkg/werbot/license",
			}, dep)
		}
	}
}
