package clientauth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The organization the user asked for reaches the server as werbot_org in both flows; without one the parameter is absent.
func TestLoginOrgParam(t *testing.T) {
	for _, tc := range []struct {
		name   string
		device bool
		org    string
	}{
		{"loopback", false, "Acme Corp"},
		{"device", true, "Acme Corp"},
		{"loopback without org", false, ""},
		{"device without org", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			as := newFakeAS(t)
			as.orgName = tc.org
			as.deviceReplies = []string{""}
			recordWaits(t)
			_, err := Login(context.Background(), t.TempDir(), as.srv.URL, LoginOptions{Device: tc.device, Org: tc.org, OpenBrowser: browse(t)})
			require.NoError(t, err)
			_, present := as.authorizeQuery["werbot_org"]
			assert.Equal(t, tc.org != "", present)
			assert.Equal(t, tc.org, as.authorizeQuery.Get("werbot_org"))
		})
	}
}

// 128 bytes pass; more bytes, or a control character, end the command before any request or browser.
func TestLoginOrgRefused(t *testing.T) {
	as := newFakeAS(t)
	as.orgName = strings.Repeat("é", 64)
	_, err := Login(context.Background(), t.TempDir(), as.srv.URL, LoginOptions{Org: as.orgName, OpenBrowser: browse(t)})
	require.NoError(t, err, "128 bytes, multi-byte characters")

	for name, org := range map[string]string{
		"129 bytes":     strings.Repeat("a", 129),
		"130 bytes":     strings.Repeat("é", 65),
		"newline":       "a\nb",
		"delete":        "a\x7fb",
		"c1 control":    "a\u0085b",
		"escape":        "\x1b[31mred",
		"invalid UTF-8": "a\xffb",
	} {
		for _, device := range []bool{false, true} {
			quiet := newFakeAS(t)
			opened := false
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second) // a missing check waits for a browser that never answers
			_, err := Login(ctx, t.TempDir(), quiet.srv.URL, LoginOptions{
				Device: device, Org: org, OpenBrowser: func(string) error { opened = true; return nil },
			})
			cancel()
			require.Error(t, err, name)
			assert.False(t, opened, name)
			quiet.mu.Lock()
			assert.Empty(t, quiet.calls, "%s: nothing was sent", name)
			quiet.mu.Unlock()
		}
	}
}

// A login that fails or is canceled leaves the saved profile, its refresh token and its certificate as they were.
func TestLoginFailureKeepsProfile(t *testing.T) {
	for _, name := range []string{"refused", "canceled", "device denied"} {
		t.Run(name, func(t *testing.T) {
			as := newFakeAS(t)
			home, p := login(t, as)
			_, err := p.Signer(context.Background(), home)
			require.NoError(t, err)
			recordWaits(t)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opts := LoginOptions{Org: "Other", OpenBrowser: browse(t)}
			switch name {
			case "refused":
				as.authorizeErr = "access_denied"
			case "canceled":
				opts.OpenBrowser = func(string) error { cancel(); return nil }
			case "device denied":
				as.deviceReplies, opts.Device = []string{"access_denied"}, true
			}
			_, err = Login(ctx, home, as.srv.URL, opts)
			require.Error(t, err)

			assert.Empty(t, as.revoked, "the old refresh token is not revoked")
			saved, err := Current(home, env(nil))
			require.NoError(t, err)
			assert.Equal(t, p.RefreshToken, saved.RefreshToken)
			assert.Equal(t, p.OrgID, saved.OrgID)
			assert.FileExists(t, filepath.Join(Dir(home, as.srv.URL), "id_ed25519-cert.pub"))

			saved.AccessExpiry = time.Now().Add(-time.Minute)
			_, err = saved.Token(context.Background())
			require.NoError(t, err, "the old refresh token still refreshes")
		})
	}
}

// The organization the session opened must be the requested one, by id in any spelling or else by name in any case.
func TestLoginOrgMismatch(t *testing.T) {
	as := newFakeAS(t)
	as.orgName = "Acme"
	home, _ := login(t, as)
	for _, org := range []string{as.orgID.String(), strings.ToUpper(as.orgID.String()), "acme", "ACME"} { // positive controls
		_, err := Login(context.Background(), home, as.srv.URL, LoginOptions{Org: org, OpenBrowser: browse(t)})
		require.NoError(t, err, org)
	}
	cur, err := Current(home, env(nil))
	require.NoError(t, err)
	_, err = cur.Signer(context.Background(), home)
	require.NoError(t, err)

	other := uuid.NewString()
	for name, tc := range map[string]struct{ org, orgName string }{
		"another id":                     {other, "Acme"},
		"another name":                   {"Beta", "Acme"},
		"an id is not read as a name":    {other, other},
		"a name is not read as an id":    {"Acme", "Beta"},
		"an id of the session as a name": {"Acme", as.orgID.String()},
	} {
		as.orgName, as.revoked = tc.orgName, ""
		before, err := Current(home, env(nil))
		require.NoError(t, err)
		_, err = Login(context.Background(), home, as.srv.URL, LoginOptions{Org: tc.org, OpenBrowser: browse(t)})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "another organization", name)
		assert.Equal(t, as.refresh+" refresh_token", as.revoked, "%s: the new token is revoked", name)
		saved, err := Current(home, env(nil))
		require.NoError(t, err)
		assert.Equal(t, before.RefreshToken, saved.RefreshToken, "%s: the old profile stays", name)
		assert.NotEqual(t, as.refresh, saved.RefreshToken, name)
		assert.FileExists(t, filepath.Join(Dir(home, as.srv.URL), "id_ed25519-cert.pub"), name)
	}
}

// Login replaces the profile under the profile lock, so a refresh in another process cannot write the old profile over it.
func TestLoginTakesProfileLock(t *testing.T) {
	as := newFakeAS(t)
	home, old := login(t, as)
	unlock, err := lockProfile(context.Background(), Dir(home, as.srv.URL))
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	done := make(chan error, 1)
	go func() {
		_, err := Login(context.Background(), home, as.srv.URL, LoginOptions{OpenBrowser: browse(t)})
		done <- err
	}()
	require.Eventually(t, func() bool { return as.count("/werbot.v1.AuthService/GetSession") >= 2 }, 5*time.Second, 5*time.Millisecond, "the login reached the replacement")
	require.Never(t, func() bool {
		saved, err := Current(home, env(nil))
		return err != nil || saved.RefreshToken != old.RefreshToken
	}, 300*time.Millisecond, 10*time.Millisecond, "the profile is not replaced while another process holds the lock")

	unlock()
	released = true
	require.NoError(t, <-done)
	saved, err := Current(home, env(nil))
	require.NoError(t, err)
	assert.NotEqual(t, old.RefreshToken, saved.RefreshToken)
}
