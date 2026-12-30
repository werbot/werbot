package oauth_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestAppUserinfo: userinfo tells an application what its ID token does,
// with the claim of its role, while the user is an enabled member and the
// client exists; else 401 and nothing about the user. The CLI still gets sub.
func TestAppUserinfo(t *testing.T) {
	s := newTokenStand(t)
	s.about.extra = map[string]any{"grafana_role": "Editor", "org_id": "other", "sub": "other"}
	want := s.aboutMember(t)
	want["grafana_role"] = "Editor"
	r := s.signIn(t)
	id := jwtPayload(t, r.IDToken)
	for k, v := range want {
		assert.Equal(t, v, id[k], "ID token: %s", k)
	}
	works := func(msg string) {
		t.Helper()
		status, _, body := s.userinfo(t, r.AccessToken)
		require.Equal(t, http.StatusOK, status, msg)
		assert.Equal(t, want, body, msg)
	}
	refused := func(msg string) {
		t.Helper()
		status, challenge, body := s.userinfo(t, r.AccessToken)
		assert.Equal(t, http.StatusUnauthorized, status, msg)
		assert.Equal(t, `Bearer error="invalid_token"`, challenge, msg)
		assert.Equal(t, map[string]any{"error": "invalid_token"}, body, msg)
	}
	works("positive control")
	c, err := s.about.Claims(t.Context(), s.fx.OrgID, s.fx.MemberID, s.site)
	require.NoError(t, err)
	s.disable(t, true)
	still, err := s.about.Claims(t.Context(), s.fx.OrgID, s.fx.MemberID, s.site)
	require.NoError(t, err)
	require.Equal(t, c, still, "Claims does not refuse a disabled member")
	s.about.asked = nil
	refused("disabled member")
	assert.Empty(t, s.about.asked, "refused before Claims")
	s.disable(t, false)
	works("enabled again")
	s.about.err = errors.New("cause-marker")
	refused("claims cannot be read")
	s.about.err, s.about.users.err = nil, errors.New("cause-marker")
	refused("membership cannot be read")
	s.about.users.err = nil

	exec(t, s.stand, "UPDATE organization SET state = 'suspended' WHERE id = $1", s.fx.OrgID)
	works("suspended organization")
	exec(t, s.stand, "UPDATE organization SET state = 'blocked' WHERE id = $1", s.fx.OrgID)
	refused("blocked organization")
	exec(t, s.stand, "UPDATE organization SET state = 'active' WHERE id = $1", s.fx.OrgID)
	works("active again")

	cli := sponsorToken(t, s.stand, s.fx.MemberID)
	status, _, body := s.userinfo(t, cli)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, map[string]any{"sub": s.fx.MemberID.String()}, body, "the CLI")

	exec(t, s.stand, "DELETE FROM oidc_app_client WHERE client_id = $1", s.client)
	refused("deleted client")
}

// TestAppUserinfoMemberRemoved: the end of the membership ends userinfo.
func TestAppUserinfoMemberRemoved(t *testing.T) {
	s := newTokenStand(t)
	token := s.signIn(t).AccessToken
	status, _, _ := s.userinfo(t, token)
	require.Equal(t, http.StatusOK, status, "positive control")
	s.removeMember(t)
	s.about.asked = nil
	status, _, body := s.userinfo(t, token)
	assert.Empty(t, s.about.asked, "refused before Claims")
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, map[string]any{"error": "invalid_token"}, body)
}

// TestAppUserinfoLog: a refusal is logged at info, a failed read at error;
// both name the client, by its row id when the row is what failed.
func TestAppUserinfoLog(t *testing.T) {
	logs := captureLogs(t)
	s := newTokenStand(t)
	token := s.signIn(t).AccessToken
	row := strings.Split(jwtPayload(t, token)["jti"].(string), ":")[1]
	logged := func(level, client string) {
		t.Helper()
		logs.Reset()
		status, _, _ := s.userinfo(t, token)
		require.Equal(t, http.StatusUnauthorized, status)
		assert.Contains(t, logs.String(), "level="+level+` msg="oauth: application client refused" client_id=`+client+" ")
	}
	s.disable(t, true)
	logged("INFO", s.client)
	s.disable(t, false)
	s.about.users.err = errors.New("cause-marker")
	logged("ERROR", s.client)
	exec(t, s.stand, "DELETE FROM oidc_app_client WHERE client_id = $1", s.client)
	logged("INFO", row)
	_, err := dbtest.OwnerPool(t, s.app).Exec(t.Context(), "ALTER TABLE oidc_app_client RENAME TO unreadable")
	require.NoError(t, err)
	logged("ERROR", row)
}

// TestAppUserinfoExpired: the usual end of an access token is told as
// RFC 6750 asks, like any other refusal.
func TestAppUserinfoExpired(t *testing.T) {
	s := newTokenStand(t)
	claims := jwtPayload(t, s.signIn(t).AccessToken)
	call := func() (status int, challenge string) {
		token, err := s.keys.Signing(time.Now()).SignJWT(claims)
		require.NoError(t, err)
		res := s.send(t, http.MethodGet, "/oauth/userinfo", nil, "Bearer "+token)
		_ = res.Body.Close()
		return res.StatusCode, res.Header.Get("WWW-Authenticate")
	}
	status, _ := call()
	require.Equal(t, http.StatusOK, status, "positive control")
	claims["exp"] = time.Now().Add(-time.Minute).Unix()
	status, challenge := call()
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, `Bearer error="invalid_token"`, challenge)
}
