package clientauth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// A process that started before a login to another organization or user (connect, mcp) must not
// take the new tokens at its next refresh: it would save them next to its own organization.
func TestTokenRefusesReplacedProfile(t *testing.T) {
	for name, change := range map[string]func(*fakeAS){
		"organization": func(as *fakeAS) { as.orgID = uuid.New(); as.orgName = "Beta" },
		"user":         func(as *fakeAS) { as.userID = uuid.New() },
	} {
		t.Run(name, func(t *testing.T) {
			as := newFakeAS(t)
			as.orgName = "Acme"
			home, _ := login(t, as)
			running, err := Current(home, env(nil))
			require.NoError(t, err)

			control, err := Current(home, env(nil)) // positive control: the profile on disk is still this one
			require.NoError(t, err)
			control.AccessExpiry = time.Now().Add(-time.Minute)
			_, err = control.Token(context.Background())
			require.NoError(t, err)

			change(as)
			_, err = Login(context.Background(), home, as.srv.URL, LoginOptions{OpenBrowser: browse(t)})
			require.NoError(t, err)
			path := filepath.Join(Dir(home, as.srv.URL), "profile.json")
			before, err := os.ReadFile(path) //nolint:gosec // test temp directory
			require.NoError(t, err)
			refreshes := as.count("refresh")

			running.AccessExpiry = time.Now().Add(-time.Minute)
			_, err = running.Token(context.Background())
			require.ErrorIs(t, err, ErrProfileChanged)
			_, err = werbotv1connect.NewAuthServiceClient(running.HTTPClient(), as.srv.URL).
				GetSession(context.Background(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
			require.ErrorIs(t, err, ErrProfileChanged, "an API call of the old process")
			_, err = running.Signer(context.Background(), home)
			require.ErrorIs(t, err, ErrProfileChanged, "a certificate renewal of the old process")

			after, err := os.ReadFile(path) //nolint:gosec // test temp directory
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "nothing was written")
			assert.Equal(t, refreshes, as.count("refresh"), "no refresh grant was sent")
		})
	}
}

// A certificate of another login (organization or user) on disk is not used by an older process: it renews, which ends in ErrProfileChanged.
func TestSignerIgnoresForeignCertificate(t *testing.T) {
	for name, change := range map[string]func(*fakeAS){
		"organization": func(as *fakeAS) { as.orgID = uuid.New(); as.orgName = "Beta" },
		"user":         func(as *fakeAS) { as.userID = uuid.New() },
	} {
		t.Run(name, func(t *testing.T) {
			as := newFakeAS(t)
			as.orgName = "Acme"
			home, running := login(t, as)
			_, err := running.Signer(context.Background(), home) // positive control: its own certificate is used
			require.NoError(t, err)
			issued := as.count("/werbot.v1.CertService/IssueUserCert")
			_, err = running.Signer(context.Background(), home)
			require.NoError(t, err)
			require.Equal(t, issued, as.count("/werbot.v1.CertService/IssueUserCert"), "a valid own certificate is not renewed")

			change(as)
			_, err = Login(context.Background(), home, as.srv.URL, LoginOptions{OpenBrowser: browse(t)})
			require.NoError(t, err)
			next, err := Current(home, env(nil))
			require.NoError(t, err)
			_, err = next.Signer(context.Background(), home) // the new login's certificate is on disk now
			require.NoError(t, err)

			running.AccessExpiry = time.Now().Add(-time.Minute)
			_, err = running.Signer(context.Background(), home)
			require.ErrorIs(t, err, ErrProfileChanged)
			assert.FileExists(t, filepath.Join(Dir(home, as.srv.URL), "id_ed25519-cert.pub"), "the new login's certificate stays")
		})
	}
}
