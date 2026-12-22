package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/clientauth"
)

func TestKubeCredentialsOutput(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, h.credentials())
	token, at := h.printedToken(t)
	assert.True(t, token != "" && token == h.apps.tokens[0], "the token of the server")
	assert.WithinDuration(t, time.Now().Add(time.Hour), at, time.Minute)
	assert.Empty(t, h.errOut.String())
	assert.Equal(t, []string{h.clusterID}, h.apps.ids)
}

func TestKubeCredentialsCache(t *testing.T) {
	h := newKubeHarness(t)
	calls := func() int { require.NoError(t, h.credentials()); h.out.Reset(); return len(h.apps.tokens) }
	assert.Equal(t, 1, calls())
	assert.Equal(t, 1, calls(), "cached")
	assertMode(t, h.cacheFile(), 0o600)

	h.apps.life = 70 * time.Second
	require.NoError(t, os.Remove(h.cacheFile()))
	assert.Equal(t, 2, calls())
	assert.Equal(t, 2, calls(), "more than a minute left")
	h.apps.life = 59 * time.Second
	require.NoError(t, os.Remove(h.cacheFile()))
	assert.Equal(t, 3, calls())
	assert.Equal(t, 4, calls(), "less than a minute left")

	h.apps.life = time.Hour
	assert.Equal(t, 5, calls())
	require.NoError(t, os.WriteFile(h.cacheFile(), []byte("not json"), 0o600))
	assert.Equal(t, 6, calls(), "a broken cache is replaced")

	// another user logs in to the same server over the old profile directory
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	p.UserID = uuid.New()
	require.NoError(t, p.Save(h.home))
	assert.Equal(t, 7, calls(), "the token of another user is not used")
	p.OrgID = uuid.New()
	require.NoError(t, p.Save(h.home))
	assert.Equal(t, 8, calls(), "nor one of another organization")
}

func TestKubeCredentialsNeedsLogin(t *testing.T) {
	const advice = "not logged in: run werbot login"
	for name, lose := range map[string]func(t *testing.T, h *kubeHarness){
		"no profile": func(t *testing.T, h *kubeHarness) { h.logout(t) },
		"refused refresh": func(t *testing.T, h *kubeHarness) {
			p, err := clientauth.Current(h.home, h.env.Getenv)
			require.NoError(t, err)
			p.AccessExpiry = time.Now().Add(-time.Minute)
			require.NoError(t, p.Save(h.home))
		},
		"refused token": func(_ *testing.T, h *kubeHarness) {
			h.apps.err = func() error { return connect.NewError(connect.CodeUnauthenticated, nil) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newKubeHarness(t)
			lose(t, h)
			assert.EqualError(t, h.credentials(), advice)
			assert.Empty(t, h.out.String())
			assert.Empty(t, h.opened, "no browser")
		})
	}
}

func TestKubeCredentialsRefused(t *testing.T) {
	h := newKubeHarness(t)
	h.su = &fakeStepUp{}
	h.apps.err = func() error { return connect.NewError(connect.CodePermissionDenied, errors.New("mfa required")) }
	assert.EqualError(t, h.credentials(), "mfa required: run werbot kube login for this cluster")
	assert.Zero(t, h.su.begun, "kubectl gives the plugin no terminal")

	h.apps.err = func() error { return connect.NewError(connect.CodeNotFound, errors.New("resource not found")) }
	assert.EqualError(t, h.credentials(), "no access to cluster "+h.clusterID)
	h.apps.err = func() error { return connect.NewError(connect.CodeUnavailable, errors.New("try later")) }
	assert.EqualError(t, h.credentials(), "try later", "other refusals keep their text")
	assert.Empty(t, h.out.String())

	calls := len(h.apps.ids)
	assert.EqualError(t, h.run("kube", "credentials", "--cluster", "../prod"), "--cluster must be the id of a cluster")
	assert.EqualError(t, h.run("kube", "credentials"), `required flag(s) "cluster" not set`)
	assert.Len(t, h.apps.ids, calls, "a name never reaches the server or the file system")
}

// The cache is replaced, never written in place: a second name of the old file
// keeps the old content.
func TestKubeCacheReplacedAtomically(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, h.credentials())
	require.NoError(t, os.WriteFile(h.cacheFile(), []byte("old"), 0o600))
	old := h.cacheFile() + ".old"
	require.NoError(t, os.Link(h.cacheFile(), old))
	require.NoError(t, h.credentials())
	require.Len(t, h.apps.tokens, 2)
	assert.True(t, readFile(t, old) == "old", "the old file was written over")
	assert.True(t, readFile(t, h.cacheFile()) != "old", "the cache holds the new token")
	assertMode(t, filepath.Dir(h.cacheFile()), 0o700)
}

// A token that cannot be cached still serves kubectl; kube login, which must
// leave no dead one behind, fails.
func TestKubeTokenNotCached(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "kube"), nil, 0o600)) // no directory can be made here
	require.NoError(t, h.credentials())
	warning := h.errOut.String()
	token, _ := h.printedToken(t)
	assert.True(t, token == h.apps.tokens[0], "the token of the server")
	assert.Contains(t, warning, "not cached")
	h.saysNoToken(t, warning)

	err := h.login()
	require.Error(t, err)
	h.saysNoToken(t, err.Error(), h.out.String(), h.errOut.String())
	assert.NoFileExists(t, h.config)
}
