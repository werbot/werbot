package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// refusedLogin: the right password of staff gives want, no session and no login that
// waits for its second factor.
func (s supportStand) refusedLogin(t *testing.T, want error) {
	t.Helper()
	state := func() []int {
		return []int{sessionsOf(t, s.pool, s.staff), count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = 'mfa_login' AND user_id = $1", s.staff)}
	}
	before := state()
	res, err := s.svc.Login(t.Context(), staffEmail, testPassword, "test")
	require.ErrorIs(t, err, want)
	assert.Empty(t, res)
	assert.Equal(t, before, state())
}

// freshFactor: every session of staff has passed a second factor just now.
func (s supportStand) freshFactor(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE user_session SET mfa_at = now() WHERE user_id = $1", s.staff)
}

// closeHome are the ways in which the organization of staff stops taking their
// password; login is what a login answers then.
var closeHome = map[string]struct {
	login error
	do    func(t *testing.T, s supportStand)
}{
	"home demands SSO": {errInvalidCredentials, func(t *testing.T, s supportStand) {
		require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
			return writeSSOEnforced(t.Context(), newStore(tx), principal.Principal{OrgID: s.home, SessionID: uuid.New()}, false, true)
		}))
	}},
	"SCIM of home disables": {ErrMembershipDisabled, func(t *testing.T, s supportStand) {
		require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonSession, func(tx pgx.Tx) error {
			return s.svc.Deprovision(t.Context(), tx, s.home, s.staff, ReasonSCIM, "scim:1")
		}))
	}},
	"no organization": {errInvalidCredentials, func(t *testing.T, s supportStand) {
		s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.home, s.staff)
	}},
}

// TestSupportLogin: a password never opens the temporary membership, with a second
// factor or without: what the own organization of staff has closed stays closed while
// the access lasts, and the answer is that of the time before. A session there that
// has ended with it does not switch either.
func TestSupportLogin(t *testing.T) {
	for name, home := range closeHome {
		t.Run(name, func(t *testing.T) {
			s := newSupportStand(t)
			assert.Equal(t, s.home, s.login(t, 0), "control")
			token := sessionIn(t, s.svc, s.pool, s.staff, s.home)
			s.freshFactor(t)
			caller := principal.With(t.Context(), sessionOf(t, s.svc, token))
			home.do(t, s)
			s.refusedLogin(t, home.login)

			s.grant(t, s.request)
			s.refusedLogin(t, home.login)
			assert.False(t, liveSession(t, s.svc, token))
			_, err := s.svc.SwitchOrganization(caller, s.customer, "test")
			require.ErrorIs(t, err, apperr.ErrUnauthenticated, "a switch under way when the session ended")
			s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", s.staff)
			s.refusedLogin(t, home.login)
			assert.Zero(t, sessionsOf(t, s.pool, s.staff))
		})
	}
}

// TestSupportLoginToken: a password login that waits for its second factor opens no
// temporary membership either, whatever organization it began in.
func TestSupportLoginToken(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	complete := func(org uuid.UUID, step int64) error {
		var raw string
		require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
			raw, err = issueToken(t.Context(), newStore(tx), tokenMFALogin, tokenClaims{OrgID: &org, UserID: &s.staff})
			return err
		}))
		_, err := s.svc.CompleteMFA(t.Context(), raw, MFAProof{TOTP: codeAt(t, s.secret, currentStep()+step)}, "test")
		return err
	}
	require.NoError(t, complete(s.home, 0), "control")
	require.ErrorIs(t, complete(s.customer, 1), ErrMembershipDisabled)
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM user_session WHERE org_id = $1", s.customer))
}

// TestSupportSessionAfterHomeCloses: when the own organization disables staff, the
// session of the customer opens nothing from that moment, before anything has removed
// the access, and a switch under way leads nowhere: neither home nor to another
// customer. A new password removes the session and opens nothing.
func TestSupportSessionAfterHomeCloses(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	other := s
	other.customer = seedOrg(t, s.pool, "Other")
	other.request = other.again(t)
	other.grant(t, other.request)
	open := func(from, to uuid.UUID) (string, error) {
		token := sessionIn(t, s.svc, s.pool, s.staff, from)
		s.freshFactor(t)
		return switchTo(t, s.svc, token, to)
	}
	_, err := open(s.home, other.customer)
	require.NoError(t, err, "control: from home")
	_, err = open(s.customer, s.home)
	require.NoError(t, err, "control: back home")
	_, err = open(s.customer, other.customer)
	require.ErrorIs(t, err, ErrSwitchRestricted, "from one access to another")

	support, err := open(s.home, s.customer)
	require.NoError(t, err)
	caller := principal.With(t.Context(), sessionOf(t, s.svc, support))
	require.True(t, liveSession(t, s.svc, support), "control")
	const signIns = "SELECT count(*) FROM user_session WHERE org_id = $1"
	before := count(t, s.pool, signIns, s.customer)
	closeHome["SCIM of home disables"].do(t, s)
	assert.False(t, liveSession(t, s.svc, support))
	assert.Equal(t, before, count(t, s.pool, signIns, s.customer), "nothing has removed it")
	_, err = s.svc.SwitchOrganization(caller, s.home, "test")
	require.ErrorIs(t, err, ErrMembershipDisabled)
	_, err = s.svc.SwitchOrganization(caller, other.customer, "test")
	require.ErrorIs(t, err, errOrgNotFound)

	var reset string
	require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		reset, err = issueToken(t.Context(), newStore(tx), tokenPasswordReset, tokenClaims{UserID: &s.staff, Email: staffEmail})
		return err
	}))
	require.NoError(t, s.svc.ResetPassword(t.Context(), reset, "new correct horse"))
	assert.Zero(t, sessionsOf(t, s.pool, s.staff), "the reset ends every session")
	res, err := s.svc.Login(t.Context(), staffEmail, "new correct horse", "test")
	require.ErrorIs(t, err, ErrMembershipDisabled)
	assert.Empty(t, res)
}
