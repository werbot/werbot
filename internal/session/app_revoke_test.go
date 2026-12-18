package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestRevokeAppSession: logout revokes the app session of a token hash in
// its pool and organization with one app.session.end (reason logout); a
// second call, another pool, another organization and an unknown hash
// revoke nothing.
func TestRevokeAppSession(t *testing.T) {
	e := newAppEnv(t)
	s, h := e.login(t)
	_, err := e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err, "positive control: a live app session")

	for name, revoke := range map[string]func() (bool, error){
		"another pool": func() (bool, error) { return e.svc.RevokeAppSession(t.Context(), e.f.OrgID, e.f.OtherGatewayID, h) },
		"another organization": func() (bool, error) {
			return e.svc.RevokeAppSession(t.Context(), dbtest.Seed(t, e.pool).OrgID, e.f.GatewayID, h)
		},
		"an unknown token": func() (bool, error) {
			return e.svc.RevokeAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, tokenHash("unknown"))
		},
	} {
		revoked, err := revoke()
		require.NoError(t, err, name)
		assert.False(t, revoked, name)
	}
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err, "still live")

	revoked, err := e.svc.RevokeAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err)
	assert.True(t, revoked)
	_, err = e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.ErrorIs(t, err, apperr.ErrNotFound, "revoked")
	revoked, err = e.svc.RevokeAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, h)
	require.NoError(t, err, "idempotent")
	assert.False(t, revoked)

	var data []string
	rows, err := e.pool.Query(t.Context(), "SELECT data::text FROM audit_event WHERE action = 'app.session.end'")
	require.NoError(t, err)
	for rows.Next() {
		var d string
		require.NoError(t, rows.Scan(&d))
		data = append(data, d)
	}
	require.NoError(t, rows.Err())
	require.Len(t, data, 1, "one app.session.end")
	assert.JSONEq(t, `{"app_session_id": "`+s.ID.String()+`", "reason": "logout"}`, data[0])
}
