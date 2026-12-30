package oauth_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestExpiredSupportMemberOAuth: once the time of a temporary member is up, no way of
// the authorization server gives them anything: a consent in the browser, a code
// approved before, a refresh token, the token of an agent, a new agent profile. The
// same calls work while the time lasts; the ones that were refused spent nothing.
func TestExpiredSupportMemberOAuth(t *testing.T) {
	agents := newAgents(time.Hour)
	s := newAgentStand(t, agents)
	staff, access := dbtest.NewSupport(t, s.pool, dbtest.Tenant{ID: s.fx.OrgID, Name: "Customer"})
	dbtest.GrantSupport(t, s.pool, access)
	exec(t, s, `INSERT INTO user_session (id, token_hash, user_id, org_id, expires_at)
		VALUES ($1, uuid_send($1), $1, $2, now() + interval '1 day')`, staff, s.fx.OrgID)
	ctx, browser := t.Context(), cookieAs(s.fx, staff)
	until := func(when string) {
		exec(t, s, "UPDATE membership SET expires_at = now() + $1::text::interval WHERE support_request_id IS NOT NULL", when)
	}

	code, verifier := login(t, s, staff)
	session := exchangeCode(t, s.srv, code, verifier, testRedirect)
	require.Equal(t, http.StatusOK, session.Status, "control: code")
	refreshed := refresh(t, s, session.RefreshToken)
	require.Equal(t, http.StatusOK, refreshed.Status, "control: refresh")
	require.Equal(t, http.StatusOK, postToken(t, s, exchangeForm(session.AccessToken), "").Status, "control: exchange")
	runs := agents.count()
	agent := dbtest.Agent(t, s.pool, s.fx.OrgID, staff, "ops")
	_, _, err := s.p.CreateAgentProfile(ctx, browser, agent, 0, "build-box")
	require.NoError(t, err, "control: agent profile")

	code, verifier = login(t, s, staff)
	approved, pending := startDevice(t, s.srv), startDevice(t, s.srv)
	require.NoError(t, s.p.ApproveDeviceCode(ctx, browser, approved.UserCode))
	_, challenge := pkce()
	request := authorize(t, s.srv, challenge, nil)

	until("-1 second")
	_, err = s.p.ApproveAuthRequest(ctx, browser, request)
	require.ErrorIs(t, err, apperr.ErrUnauthenticated, "consent")
	require.ErrorIs(t, s.p.ApproveDeviceCode(ctx, browser, pending.UserCode), apperr.ErrUnauthenticated, "device consent")
	requireInvalidGrant(t, exchangeCode(t, s.srv, code, verifier, testRedirect))
	requireInvalidGrant(t, poll(t, s.srv, approved.DeviceCode))
	requireInvalidGrant(t, refresh(t, s, refreshed.RefreshToken))
	assert.Equal(t, "invalid_grant", postToken(t, s, exchangeForm(session.AccessToken), "").Error)
	assert.Equal(t, runs, agents.count(), "no run starts")
	_, _, err = s.p.CreateAgentProfile(ctx, browser, agent, 0, "build-box")
	require.ErrorIs(t, err, apperr.ErrUnauthenticated, "agent profile")

	_, err = dbtest.OwnerPool(t, s.pool).Exec(ctx, "ALTER TABLE membership DISABLE TRIGGER membership_support_fixed")
	require.NoError(t, err, "the test turns the clock back")
	until("1 hour")
	_, err = s.p.ApproveAuthRequest(ctx, browser, request)
	require.NoError(t, err)
	require.NoError(t, s.p.ApproveDeviceCode(ctx, browser, pending.UserCode))
	assert.Equal(t, http.StatusOK, exchangeCode(t, s.srv, code, verifier, testRedirect).Status)
	assert.Equal(t, http.StatusOK, poll(t, s.srv, approved.DeviceCode).Status)
	assert.Equal(t, http.StatusOK, refresh(t, s, refreshed.RefreshToken).Status)
	assert.Equal(t, http.StatusOK, postToken(t, s, exchangeForm(session.AccessToken), "").Status)
}
