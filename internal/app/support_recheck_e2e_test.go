//go:build unix

package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
)

// provider is an identity provider of the own organization of sam, where sam has signed
// in with the account sub-sam.
func (s *supportE2E) provider(t *testing.T) *oidctest.OP {
	t.Helper()
	op := oidctest.NewOP(t)
	plain := httptest.NewServer(op.Config.Handler) // the server of the test does not know the certificate of op
	t.Cleanup(plain.Close)
	op.URL = plain.URL
	op.SetUser("sub-sam", map[string]any{"email": s.emailOf(t, s.sam), "email_verified": true})
	s.ok(t, s.samHome, "/werbot.v1.IdentityProviderService/CreateIdentityProvider", `{"name": "corp", "issuer": "`+op.URL+`", "clientId": "`+oidctest.ClientID+`",
		"clientSecret": "`+oidctest.ClientSecret+`", "enabled": true}`)
	var id string
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id::text FROM idp_oidc WHERE org_id = $1", s.home).Scan(&id))
	browser, _ := jarClient(t, http.DefaultTransport)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.base+"/api/oidc/"+id+"/start?next=/", nil)
	require.NoError(t, err)
	res, err := browser.Do(req) // by the provider and back
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	require.NoError(t, res.Body.Close())
	require.Equal(t, 1, countRows(t, s.sys, "SELECT count(*) FROM user_idp_link WHERE user_id = $1 AND refresh_ciphertext IS NOT NULL", s.sam), "ended at %s", res.Request.URL)
	return op
}

// TestE2ESupportProviderRefuses: the job idp.recheck of the server asks the identity
// provider of the own organization about sam. While it does not answer the access goes
// on; once it refuses the account (invalid_grant) the access is over at once.
func TestE2ESupportProviderRefuses(t *testing.T) {
	s := startSupportE2E(t)
	svc, untouched := s.st.services(t), s.untouched(t, s.other.ID)
	op := s.provider(t)
	recheck := func() {
		t.Helper()
		s.exec(t, "UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours' WHERE user_id = $1", s.sam)
		_, err := svc.Jobs.Insert(t.Context(), oidclogin.RecheckArgs{}, nil)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return countRows(t, s.sys, "SELECT count(*) FROM river_job WHERE kind = 'idp.recheck' AND state <> 'completed'") == 0
		}, 10*time.Second, 10*time.Millisecond)
	}

	s.losing(t, svc, "requester_signed_out", func() {
		op.SetDown(true)
		recheck()
		assert.Equal(t, 1, countRows(t, s.sys, "SELECT count(*) FROM membership WHERE user_id = $1 AND org_id = $2 AND disabled_at IS NULL", s.sam, s.customer.ID))
		op.SetDown(false)
		op.Disable("sub-sam")
		recheck()
	})
	s.asksAgain(t, "")
	untouched()
}
