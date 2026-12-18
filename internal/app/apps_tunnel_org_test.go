package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
)

// otherOrg makes MemberID a member of a second organization with a pool and
// a live CLI session there.
func (s appsStage) otherOrg(t *testing.T) (org, pool, cli uuid.UUID) {
	t.Helper()
	org = dbtest.Org(t, s.pool)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", org, s.f.MemberID)
	require.NoError(t, s.pool.QueryRow(context.Background(), `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', sha256(gen_random_uuid()::text::bytea), now() + interval '1 hour', now() + interval '1 day') RETURNING id`,
		org, s.f.MemberID).Scan(&cli))
	return org, dbtest.Gateway(t, s.pool, org, "gw-other"), cli
}

func (s appsStage) appSessions(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM app_session").Scan(&n))
	return n
}

// A user of two organizations: a token of the other organization is not a
// subject of this one and opens no app session here; a login code of this
// organization never redeems on the other's pool and stays unspent.
func TestTunnelAppsOtherOrg(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	org, pool, cli := s.otherOrg(t)
	tok := s.accessToken(t, org, s.f.MemberID, cli, nil)
	apps := s.d.Apps.(tunnelApps)

	_, err := apps.tokenSubject(ctx, org, tok)
	require.NoError(t, err, "a subject of its own organization")
	_, err = apps.tokenSubject(ctx, s.f.OrgID, tok)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a subject of another organization")
	_, err = s.d.Apps.RedeemToken(ctx, s.gw(), s.site, tok)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "redeeming a token on the other organization's site")
	assert.Zero(t, s.appSessions(t), "no app session row")

	code := s.code(t, s.site)
	_, _, err = s.d.Apps.RedeemCode(ctx, tunnel.Gateway{ID: pool, InstanceID: uuid.New(), OrgID: org}, s.site, code, appsTestState)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a code on the other organization's pool")
	_, _, err = s.d.Apps.RedeemCode(ctx, s.gw(), s.site, code, appsTestState)
	require.NoError(t, err, "the refused code stays unspent")
}

// A token of a member who must enroll a second factor (require_mfa all, no
// factor) opens no app session; with a factor it opens one.
func TestTunnelRedeemAccessTokenMFAEnrollment(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	s.exec(t, "UPDATE org_setting SET require_mfa = 'all' WHERE org_id = $1", s.f.OrgID)
	tok := s.accessToken(t, s.f.OrgID, s.f.MemberID, s.certIdentity(t, s.f.MemberID).CLISessionID, nil)
	_, err := s.d.Apps.RedeemToken(ctx, s.gw(), s.site, tok)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Zero(t, s.appSessions(t), "no app session row")

	dbtest.Fixture{}.TOTP(t, s.pool, s.stage4.d.Box, s.f.MemberID)
	_, err = s.d.Apps.RedeemToken(ctx, s.gw(), s.site, tok)
	require.NoError(t, err, "a member with a factor")
	assert.Equal(t, 1, s.appSessions(t))
}
