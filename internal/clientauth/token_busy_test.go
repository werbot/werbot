package clientauth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTokenServerBusy: a server that cannot look the refresh token up is asked again. When it
// does not get better, the saved profile stays as it is and a later command uses it.
func TestTokenServerBusy(t *testing.T) {
	as := newFakeAS(t)
	home, p := login(t, as)
	waits := recordWaits(t)
	expireSoon(t, home, p)
	path := filepath.Join(Dir(home, p.Server), "profile.json")
	saved, err := os.ReadFile(path) //nolint:gosec // the profile of this test
	require.NoError(t, err)

	as.refreshErrs = []string{codeBusy, codeBusy, codeBusy}
	_, err = p.Token(context.Background())
	require.ErrorIs(t, err, ErrServerBusy)
	require.NotErrorIs(t, err, ErrLoginRequired)
	assert.Equal(t, []time.Duration{refreshPause, refreshPause}, *waits)
	now, err := os.ReadFile(path) //nolint:gosec // the profile of this test
	require.NoError(t, err)
	assert.Equal(t, string(saved), string(now))
	assert.NoFileExists(t, filepath.Join(Dir(home, p.Server), ".lock"))

	as.refreshErrs = []string{codeBusy}
	later, err := Current(home, env(nil))
	require.NoError(t, err)
	tok, err := later.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "access-2", tok)
	assert.Len(t, *waits, 3)

	expireSoon(t, home, later)
	as.refreshErrs = []string{codeBusy, "invalid_grant"}
	_, err = later.Token(context.Background())
	require.ErrorIs(t, err, ErrLoginRequired, "a refusal is one, also after a busy answer")
}

// TestLoginDeviceBusy: a busy server does not end the polling.
func TestLoginDeviceBusy(t *testing.T) {
	as := newFakeAS(t)
	as.deviceReplies = []string{codeBusy, ""}
	waits := recordWaits(t)
	_, err := Login(context.Background(), t.TempDir(), as.srv.URL, LoginOptions{Device: true})
	require.NoError(t, err)
	assert.Len(t, *waits, 1)
}
