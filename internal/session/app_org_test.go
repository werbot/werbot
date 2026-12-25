package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A user who belongs to two organizations: the CLI session of the other
// organization never opens an app session of this one, and no row is written.
func TestRedeemAppTokenOtherOrgCLISession(t *testing.T) {
	e := newAppEnv(t)
	other := dbtest.Org(t, e.pool)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other, e.f.MemberID)
	cli := e.scalarID(t, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', sha256(gen_random_uuid()::text::bytea), now() + interval '1 hour', now() + interval '1 day') RETURNING id`,
		other, e.f.MemberID)
	sub := TokenSubject{UserID: e.f.MemberID, CLISessionID: cli, Expiry: time.Now().Add(time.Hour)}
	_, err := e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("other-org"), sub)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	require.Zero(t, e.count(t, "SELECT count(*) FROM app_session"))

	sub.CLISessionID = e.cliSession(t, e.f.MemberID)
	_, err = e.svc.RedeemAppToken(t.Context(), e.f.OrgID, e.f.GatewayID, e.site, tokenHash("own-org"), sub)
	require.NoError(t, err, "the CLI session of this organization")
}
