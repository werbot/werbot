package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// formLogin signs bob, who has the TOTP secret, in to org with the login form
// of a provider; the step it returns finishes the second factor.
func (s passwordStand) formLogin(t *testing.T, org uuid.UUID, secret string) func() error {
	t.Helper()
	ref := linkRef(s.pool, org, seedProvider(t, s.pool, org, "corp", true))
	ref.Kind, ref.Password = "ldap", true
	res, err := s.svc.ExternalLogin(t.Context(), ref, externalIn("sub-bob", "bob@example.com"), "test")
	require.NoError(t, err)
	require.NotEmpty(t, res.MFAToken)
	proof := MFAProof{TOTP: codeAt(t, secret, currentStep())}
	return func() error {
		_, err := s.svc.CompleteMFA(context.Background(), res.MFAToken, proof, "test")
		return err
	}
}

// revoke ends bob's sessions in org as an SSF event does.
func (s passwordStand) revoke() error {
	return dbx.InOrg(context.Background(), s.svc.pool, s.org, uuid.Nil, s.revokeIn)
}

func (s passwordStand) revokeIn(tx pgx.Tx) error {
	return s.svc.RevokeSessions(context.Background(), tx, s.org, s.bob, ReasonSSF)
}

// approveDevice stores a device code that the browser session of bob approved.
func (s passwordStand) approveDevice(t *testing.T) {
	t.Helper()
	_, err := s.pool.Exec(t.Context(), `INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, status, user_id, org_id, approved_session, expires_at)
		SELECT uuid_send(gen_random_uuid()), gen_random_uuid()::text, 'werbot-cli', '{}', 'approved', user_id, org_id, id, now() + interval '10 minutes'
		FROM user_session WHERE user_id = $1`, s.bob)
	require.NoError(t, err)
}

// approveLoopback stores a loopback code that the browser session of bob approved.
func (s passwordStand) approveLoopback(t *testing.T) {
	t.Helper()
	_, err := s.pool.Exec(t.Context(), `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, user_id, org_id, approved_session, expires_at)
		SELECT 'werbot-cli', 'http://127.0.0.1/cb', 'x', '{}', user_id, org_id, id, now() + interval '10 minutes' FROM user_session WHERE user_id = $1`, s.bob)
	require.NoError(t, err)
}

// TestSecondFactorEndsWithRevoke: a login that waits for its second factor, of
// a provider's form too, ends with the sessions of its organization. Those of
// another organization and of a colleague go on, also when the revoke runs as
// werbot_system, as that of a user SCIM creates inactive.
func TestSecondFactorEndsWithRevoke(t *testing.T) {
	for name, revoke := range map[string]func(passwordStand) error{
		"in the organization": passwordStand.revoke,
		"as the system": func(s passwordStand) error {
			return dbx.System(context.Background(), s.svc.pool, dbx.ReasonModule, s.revokeIn)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPasswordStand(t)
			s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
			secret := dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.bob)
			here, home := s.formLogin(t, s.org, secret), s.formLogin(t, s.home, secret)
			_, err := s.pool.Exec(t.Context(), `INSERT INTO one_time_token (token_hash, kind, org_id, user_id, expires_at)
				SELECT '\x01', 'mfa_login', $1, id, now() + interval '5 minutes' FROM users WHERE login = 'olga'`, s.org)
			require.NoError(t, err)

			require.NoError(t, revoke(s))
			require.ErrorIs(t, here(), errInvalidToken)
			assert.Zero(t, sessionsOf(t, s.pool, s.bob))
			require.NoError(t, home(), "the other organization")
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE token_hash = '\\x01' AND used_at IS NULL"), "a colleague")
			require.NoError(t, s.svc.RevokeUserSessions(t.Context(), s.org, uuid.New(), "idp"), "a member who is gone has nothing left")
		})
	}
}

// TestSecondFactorDuringRevoke: the second factor locks the membership before
// its token, as a revoke does, so they do not deadlock and no session stays.
func TestSecondFactorDuringRevoke(t *testing.T) {
	stand := func(t *testing.T) (passwordStand, func() error) {
		t.Helper()
		s := newPasswordStand(t)
		s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
		return s, s.formLogin(t, s.org, dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.bob))
	}
	t.Run("second factor first", func(t *testing.T) {
		s, finish := stand(t)
		first, second := dbtest.InOrder(t, s.pool, finish, s.revoke, "SELECT 1 FROM totp_secret WHERE user_id = $1 FOR UPDATE", s.bob)
		require.NoError(t, first, "control: it succeeds")
		require.NoError(t, second)
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
	})
	t.Run("revoke first", func(t *testing.T) {
		s, finish := stand(t)
		first, second := dbtest.InOrder(t, s.pool, s.revoke, finish, "SELECT 1 FROM user_session WHERE user_id = $1 FOR UPDATE", s.bob)
		require.NoError(t, first)
		require.ErrorIs(t, second, errInvalidToken)
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
	})
}

// TestRevokeCountsSessions: the count is the browser and CLI sessions that
// ended, not the codes and logins that went with them.
func TestRevokeCountsSessions(t *testing.T) {
	s := newPasswordStand(t)
	s.formLogin(t, s.org, dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.bob))
	s.approveDevice(t)
	revoke := func() (n int64) {
		t.Helper()
		require.NoError(t, dbx.InOrg(t.Context(), s.svc.pool, s.org, uuid.Nil, func(tx pgx.Tx) (err error) {
			n, err = s.svc.revokeUserSessionsTx(t.Context(), tx, s.org, s.bob, "idp")
			return err
		}))
		return n
	}
	assert.Equal(t, int64(2), revoke(), "the browser and the CLI session")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM oauth_device_code"))
	_, err := s.pool.Exec(t.Context(), "UPDATE one_time_token SET used_at = NULL")
	require.NoError(t, err)
	assert.Zero(t, revoke(), "a pending login alone is no session")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE used_at IS NULL"), "but it ends")
}

// TestNewPasswordDuringRevoke: a new password reaches the codes its own session
// approved and the pending logins in the order of a revoke, whose deletion of
// that session takes the loopback codes, then the device codes: no deadlock.
func TestNewPasswordDuringRevoke(t *testing.T) {
	stand := func(t *testing.T) (passwordStand, func() error, func() error) {
		t.Helper()
		s := newPasswordStand(t)
		s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
		finish := s.formLogin(t, s.org, dbtest.Fixture{}.TOTP(t, s.pool, s.svc.cfg.Box, s.bob))
		s.approveLoopback(t)
		s.approveDevice(t)
		s.approveDevice(t)
		return s, finish, func() error { return s.svc.ChangePassword(s.ctx, testPassword, nextPassword) }
	}
	t.Run("revoke first", func(t *testing.T) {
		s, finish, change := stand(t)
		first, second := dbtest.InOrder(t, s.pool, s.revoke, change, "SELECT 1 FROM oauth_device_code WHERE user_id = $1 FOR UPDATE", s.bob)
		require.NoError(t, first)
		require.NoError(t, second)
		require.ErrorIs(t, finish(), errInvalidToken)
	})
	t.Run("new password first", func(t *testing.T) {
		s, finish, change := stand(t)
		first, second := dbtest.InOrder(t, s.pool, change, s.revoke,
			"SELECT 1 FROM oauth_device_code WHERE id = (SELECT max(id::text)::uuid FROM oauth_device_code) FOR UPDATE")
		require.NoError(t, first)
		require.NoError(t, second)
		require.ErrorIs(t, finish(), errInvalidToken)
		assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM oauth_auth_request")+count(t, s.pool, "SELECT count(*) FROM oauth_device_code"))
	})
}

// TestRevokeEndsCodesBeforeCLISessions: revokeSessions is right without a lock
// on the membership too. It deletes the browser sessions, and with them the
// codes, first: it waits there for an exchange, whose CLI session it then sees.
func TestRevokeEndsCodesBeforeCLISessions(t *testing.T) {
	s := newCLIStand(t)
	org := seedOrg(t, s.pool, "Acme")
	alice := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, seedUser(t, s.pool, org, "alice", principal.RoleMember), org))
	agent := dbtest.Agent(t, s.pool, org, alice.UserID, "client")
	code, verifier := rand.Text(), rand.Text()+rand.Text()
	challenge := sha256.Sum256([]byte(verifier))
	_, err := s.pool.Exec(t.Context(), `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, code_hash, scopes, user_id, org_id, agent_id, approved_session, expires_at)
		SELECT $1, 'http://127.0.0.1/cb', $2, $3, '{openid,offline_access}', user_id, org_id, $4, id, now() + interval '10 minutes' FROM user_session WHERE id = $5`,
		oauth.ClientCLI, base64.RawURLEncoding.EncodeToString(challenge[:]), hashSecret(code), agent, alice.SessionID)
	require.NoError(t, err)
	// The exchange locks the organization before it spends the code; the new
	// session refers to the agent, so there it holds the code.
	first, second := dbtest.InOrder(t, s.pool, func() error {
		var tr cliTokens
		if s.postForm(t, "/oauth/token", url.Values{
			"grant_type": {"authorization_code"}, "client_id": {oauth.ClientCLI}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {"http://127.0.0.1/cb"},
		}, &tr) != http.StatusOK {
			return errors.New(tr.Error)
		}
		return nil
	}, func() error {
		return dbx.InOrg(context.Background(), s.svc.pool, org, uuid.Nil, func(tx pgx.Tx) error {
			_, _, err := revokeSessions(context.Background(), newStore(tx), org, alice.UserID, "idp")
			return err
		})
	}, "SELECT 1 FROM agent WHERE id = $1 FOR UPDATE", agent)
	require.NoError(t, first, "control: the exchange succeeds")
	require.NoError(t, second)
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM cli_session WHERE user_id = $1", alice.UserID), "control: it opened a session")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM cli_session WHERE user_id = $1 AND revoked_at IS NULL", alice.UserID))
}
