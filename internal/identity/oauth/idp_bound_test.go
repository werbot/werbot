package oauth_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// TestApprovalCarriesIdPBound: each of the three approvals gives the
// cli_session the idp_bound of the browser session that approved it; a
// refresh keeps the session and the value. An agent token names the session
// of its sponsor and has no value of its own.
func TestApprovalCarriesIdPBound(t *testing.T) {
	s := newCIMDStand(t)
	approve := func(t *testing.T, browser principal.Principal, id uuid.UUID) string {
		t.Helper()
		redirect, err := s.p.ApproveAuthRequest(t.Context(), browser, id)
		require.NoError(t, err)
		return callback(t, s.srv, redirect).Query().Get("code")
	}
	cliRefresh := func(t *testing.T, token string) tokenResponse { t.Helper(); return refresh(t, s.stand, token) }
	for name, way := range map[string]struct {
		open    func(t *testing.T, browser principal.Principal) tokenResponse
		refresh func(t *testing.T, token string) tokenResponse
	}{
		"loopback": {refresh: cliRefresh, open: func(t *testing.T, browser principal.Principal) tokenResponse {
			t.Helper()
			verifier, challenge := pkce()
			return exchangeCode(t, s.srv, approve(t, browser, authorize(t, s.srv, challenge, nil)), verifier, testRedirect)
		}},
		"device": {refresh: cliRefresh, open: func(t *testing.T, browser principal.Principal) tokenResponse {
			t.Helper()
			dr := startDevice(t, s.srv)
			require.NoError(t, s.p.ApproveDeviceCode(t.Context(), browser, dr.UserCode))
			return poll(t, s.srv, dr.DeviceCode)
		}},
		"metadata document client": {
			refresh: func(t *testing.T, token string) tokenResponse {
				t.Helper()
				return s.token(t, map[string][]string{"grant_type": {"refresh_token"}, "refresh_token": {token}})
			},
			open: func(t *testing.T, browser principal.Principal) tokenResponse {
				t.Helper()
				verifier, challenge := pkce()
				return s.token(t, codeForm(approve(t, browser, s.authorize(t, challenge)), verifier, s.resource))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, bound := range []bool{true, false} {
				browser := cookieAs(s.fx, s.fx.MemberID)
				browser.IdPBound = bound
				tr := way.open(t, browser)
				require.Equal(t, http.StatusOK, tr.Status, tr.Error)
				id := sessionOf(t, tr.AccessToken)
				assert.Equal(t, 1, count(t, s.stand, "cli_session WHERE id = $1 AND idp_bound = $2", id, bound), "bound %v", bound)

				tr = way.refresh(t, tr.RefreshToken)
				require.Equal(t, http.StatusOK, tr.Status, tr.Error)
				require.Equal(t, id, sessionOf(t, tr.AccessToken), "the same session")
				assert.Equal(t, 1, count(t, s.stand, "cli_session WHERE id = $1 AND idp_bound = $2", id, bound), "refreshed, bound %v", bound)
			}
		})
	}

	_, profile, err := s.p.CreateAgentProfile(t.Context(), cookieAs(s.fx, s.fx.MemberID), s.agents.agentID, time.Hour, "ci")
	require.NoError(t, err)
	require.NotEmpty(t, profile)
	assert.Equal(t, 1, count(t, s.stand, "cli_session WHERE agent_id = $1 AND client_id = 'werbot-cli' AND idp_bound", s.agents.agentID), "an agent profile")
}
