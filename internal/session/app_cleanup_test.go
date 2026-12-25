package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStaleAppRowsDeleted: opening a code removes the organization's codes
// expired over an hour ago, redeeming one removes its app sessions expired
// over seven days ago; younger rows stay.
func TestStaleAppRowsDeleted(t *testing.T) {
	e := newAppEnv(t)
	code := func(age string) {
		e.exec(t, `INSERT INTO app_login_code (code_hash, state_hash, org_id, user_id, resource_id, gateway_id, user_session_id, expires_at)
			VALUES (sha256(gen_random_uuid()::text::bytea), sha256(gen_random_uuid()::text::bytea), $1, $2, $3, $4, $5, now() - $6::interval)`,
			e.f.OrgID, e.f.MemberID, e.site, e.f.GatewayID, e.userSession, age)
	}
	session := func(age string) {
		e.exec(t, `INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, expires_at)
			VALUES ($1, $2, $3, $4, sha256(gen_random_uuid()::text::bytea), $5, now() - $6::interval)`,
			e.f.OrgID, e.f.MemberID, e.site, e.f.GatewayID, e.userSession, age)
	}
	code("2 hours")
	code("30 minutes")
	session("8 days")
	session("6 days")

	c := e.openCode(t)
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM app_login_code"), "the young expired code and the new one stay")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM app_login_code WHERE expires_at < now() - interval '1 hour'"))

	_, _, err := e.redeem(t, c)
	require.NoError(t, err)
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM app_session"), "the young expired session and the new one stay")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM app_session WHERE expires_at < now() - interval '7 days'"))
}
