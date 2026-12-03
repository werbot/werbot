package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/clientauth"
)

func TestHostCommands(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.run("host", "--help"))
	for _, sub := range []string{"enroll", "renew", "status"} {
		assert.Contains(t, h.out.String(), sub)
	}
	h.out.Reset()
	require.NoError(t, h.run("host", "enroll", "--help"))
	assert.NotContains(t, h.out.String(), "--token ", "the token never travels in argv")

	assert.EqualError(t, checkHostPlatform("darwin", "enroll", 0), "host enroll is supported on linux only")
	assert.EqualError(t, checkHostPlatform("windows", "status", 0), "host status is supported on linux only")
	assert.EqualError(t, checkHostPlatform("linux", "renew", 1000), "werbot host must run as root")
	assert.NoError(t, checkHostPlatform("linux", "renew", 0))

	for args, want := range map[string]string{ //nolint:gosec // flag lines, no credentials
		"enroll --token abc --token-file x":               "unknown flag: --token",
		"enroll":                                          `required flag(s) "token-file" not set`,
		"enroll --token-file x --name web":                "--name needs --register",
		"enroll --token-file x --label env=prod":          "--label needs --register",
		"enroll --token-file x --pool p":                  "--pool needs --register",
		"enroll --token-file x --register --name web":     "--register needs --login",
		"enroll --token-file x --register --login deploy": "--register needs --name",
		"renew extra":                                     "unknown command",
	} {
		err := h.run(append([]string{"host"}, strings.Fields(args)...)...)
		assert.ErrorContains(t, err, want, args)
	}
}

// TestHostCommandsNoLogin: host commands run without a profile and never
// answer "login required". requireLogin around "host" would wrap its nil
// RunE into a closure that panics, so plain "werbot host" catches the wiring.
func TestHostCommandsNoLogin(t *testing.T) {
	h := newHarness(t)
	h.logout(t)
	require.NoError(t, h.run("host"))
	assert.Contains(t, h.out.String(), "enroll")
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		t.Skip("as root on linux the subcommands would read the real /etc/ssh/werbot")
	}
	for _, sub := range []string{"status", "renew"} {
		err := h.run("host", sub)
		require.Error(t, err, sub) // not linux or not root
		assert.NotErrorIs(t, err, clientauth.ErrLoginRequired, sub)
	}
}

func TestOpenToken(t *testing.T) {
	h := newHarness(t)
	h.env.Stdin = strings.NewReader("wht_stdin\n")
	r, err := openToken(h.env, "-")
	require.NoError(t, err)
	b, _ := io.ReadAll(r)
	assert.Equal(t, "wht_stdin\n", string(b))

	p := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(p, []byte("wht_file"), 0o600))
	r, err = openToken(h.env, p)
	require.NoError(t, err)
	b, _ = io.ReadAll(r)
	require.NoError(t, r.Close())
	assert.Equal(t, "wht_file", string(b))

	_, err = openToken(h.env, filepath.Join(t.TempDir(), "missing"))
	assert.True(t, errors.Is(err, os.ErrNotExist))
}
