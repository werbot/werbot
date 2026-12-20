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

// When the profile cannot be replaced, the old profile and its token stay and only the new token is revoked.
func TestLoginReplacementFails(t *testing.T) {
	as := newFakeAS(t)
	home, _ := login(t, as)
	_, err := Login(context.Background(), home, as.srv.URL, LoginOptions{OpenBrowser: browse(t)}) // positive control: replacing works
	require.NoError(t, err)
	cur, err := Current(home, env(nil))
	require.NoError(t, err)
	oldRefresh := cur.RefreshToken
	as.mu.Lock()
	as.revokes = nil
	as.mu.Unlock()

	current := filepath.Join(home, "current") // a directory in its place makes the final write fail
	require.NoError(t, os.Remove(current))
	require.NoError(t, os.MkdirAll(filepath.Join(current, "x"), 0o700))
	_, err = Login(context.Background(), home, as.srv.URL, LoginOptions{OpenBrowser: browse(t)})
	require.Error(t, err)

	as.mu.Lock()
	defer as.mu.Unlock()
	assert.Equal(t, []string{as.refresh}, as.revokes, "only the new token is revoked")
	assert.NotEqual(t, oldRefresh, as.refresh)
	saved, err := load(home, as.srv.URL)
	require.NoError(t, err)
	assert.Equal(t, oldRefresh, saved.RefreshToken, "profile.json still holds the old session")
}

// A login canceled while it waits for the profile lock still ends the session it opened.
func TestLoginCanceledRevokesNewSession(t *testing.T) {
	as := newFakeAS(t)
	home, old := login(t, as)
	unlock, err := lockProfile(context.Background(), Dir(home, as.srv.URL))
	require.NoError(t, err)
	defer unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Login(ctx, home, as.srv.URL, LoginOptions{OpenBrowser: browse(t)})
		done <- err
	}()
	require.Eventually(t, func() bool { return as.count("/werbot.v1.AuthService/GetSession") >= 2 }, 5*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	as.mu.Lock()
	defer as.mu.Unlock()
	assert.Equal(t, []string{as.refresh}, as.revokes, "the new token is revoked although the login was canceled")
	saved, err := load(home, as.srv.URL)
	require.NoError(t, err)
	assert.Equal(t, old.RefreshToken, saved.RefreshToken)
}
