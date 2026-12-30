package oauth_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	oldPassword  = "correct horse battery"
	nextPassword = "another horse battery"
)

// passwordStand is a cimdStand whose member has oldPassword and a CLI session:
// the row at which a new password stops inside its transaction.
type passwordStand struct {
	cimdStand
	svc   *identity.Service
	mails *dbtest.Mails
	cli   uuid.UUID
}

func newPasswordStand(t *testing.T) passwordStand {
	t.Helper()
	s := passwordStand{cimdStand: newCIMDStand(t), mails: &dbtest.Mails{}}
	s.svc = identity.New(s.app, s.mails, identity.Config{WebURL: testWebURL, MailDelivery: true, Box: testBox(t)})
	require.NoError(t, s.reset(t, oldPassword)())
	exec(t, s.stand, `INSERT INTO user_session (id, token_hash, user_id, org_id, expires_at)
		SELECT user_id, uuid_send(user_id), user_id, org_id, now() + interval '1 day' FROM membership WHERE user_id = $1`, s.fx.MemberID)
	s.cli = s.fx.MCPSession(t, s.pool, s.fx.MemberID, s.agents.agentID)
	return s
}

// reset requests a reset of the member's password and returns the step that
// sets password.
func (s passwordStand) reset(t *testing.T, password string) func() error {
	t.Helper()
	var email string
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", s.fx.MemberID).Scan(&email))
	require.NoError(t, s.svc.RequestPasswordReset(t.Context(), email))
	mails := s.mails.Of("password_reset")
	_, raw, _ := strings.Cut(mails[len(mails)-1].Data["url"], "/reset-password/")
	return func() error { return s.svc.ResetPassword(context.Background(), raw, password) }
}

// requireNothingLeft checks that the member has no live CLI session and no
// approved code.
func (s passwordStand) requireNothingLeft(t *testing.T) {
	t.Helper()
	for what, q := range map[string]string{
		"CLI sessions": "SELECT count(*) FROM cli_session WHERE user_id = $1 AND revoked_at IS NULL",
		"codes":        "SELECT count(*) FROM oauth_auth_request WHERE user_id = $1",
		"device codes": "SELECT count(*) FROM oauth_device_code WHERE user_id = $1 AND status = 'approved'",
	} {
		var n int
		require.NoError(t, s.pool.QueryRow(t.Context(), q, s.fx.MemberID).Scan(&n))
		assert.Zero(t, n, what)
	}
}

func (tr tokenResponse) err() error {
	if tr.Error != "" {
		return errors.New(tr.Error)
	}
	return nil
}

// cliGrants are the ways to a CLI session; refused is the answer of one that
// comes after the new password.
var cliGrants = map[string]struct {
	prepare func(*testing.T, passwordStand) func() error
	refused string
}{
	"code exchange": {refused: "invalid_grant", prepare: func(t *testing.T, s passwordStand) func() error {
		code, verifier := login(t, s.stand, s.fx.MemberID)
		return func() error { return exchangeCode(t, s.srv, code, verifier, testRedirect).err() }
	}},
	"MCP code exchange": {refused: "invalid_grant", prepare: func(t *testing.T, s passwordStand) func() error {
		code, verifier := s.login(t)
		return func() error { return s.token(t, codeForm(code, verifier, s.resource)).err() }
	}},
	"device code exchange": {refused: "access_denied", prepare: func(t *testing.T, s passwordStand) func() error {
		dr := startDevice(t, s.srv)
		require.NoError(t, s.p.ApproveDeviceCode(t.Context(), cookieAs(s.fx, s.fx.MemberID), dr.UserCode))
		return func() error { return poll(t, s.srv, dr.DeviceCode).err() }
	}},
	"approval": {refused: apperr.ErrUnauthenticated.Error(), prepare: func(t *testing.T, s passwordStand) func() error {
		_, challenge := pkce()
		id := authorize(t, s.srv, challenge, nil)
		return func() error {
			_, err := s.p.ApproveAuthRequest(context.Background(), cookieAs(s.fx, s.fx.MemberID), id)
			return err
		}
	}},
	"MCP consent": {refused: apperr.ErrUnauthenticated.Error(), prepare: func(t *testing.T, s passwordStand) func() error {
		_, challenge := pkce()
		id := s.authorize(t, challenge)
		return func() error {
			_, err := s.p.ApproveAuthRequest(context.Background(), cookieAs(s.fx, s.fx.MemberID), id)
			return err
		}
	}},
	"device approval": {refused: apperr.ErrUnauthenticated.Error(), prepare: func(t *testing.T, s passwordStand) func() error {
		dr := startDevice(t, s.srv)
		return func() error {
			return s.p.ApproveDeviceCode(context.Background(), cookieAs(s.fx, s.fx.MemberID), dr.UserCode)
		}
	}},
	"agent profile": {refused: apperr.ErrUnauthenticated.Error(), prepare: func(_ *testing.T, s passwordStand) func() error {
		return func() error {
			_, _, err := s.p.CreateAgentProfile(context.Background(), cookieAs(s.fx, s.fx.MemberID), s.agents.agentID, 0, "box")
			return err
		}
	}},
	"agent profile from a CLI": {refused: apperr.ErrUnauthenticated.Error(), prepare: func(_ *testing.T, s passwordStand) func() error {
		p := s.fx.Principal(s.fx.MemberID)
		p.AuthMethod, p.CLISessionID = principal.AuthMethodOAuth, s.cli
		return func() error {
			_, _, err := s.p.CreateAgentProfile(context.Background(), p, s.agents.agentID, 0, "box")
			return err
		}
	}},
}

// TestCLIGrantDuringReset: an approval, an exchange or a new agent profile that
// meets a password reset leaves no CLI session, whichever commits first.
func TestCLIGrantDuringReset(t *testing.T) {
	for name, g := range cliGrants {
		t.Run(name+" before a reset", func(t *testing.T) {
			s := newPasswordStand(t)
			grant := g.prepare(t, s)
			reset := dbtest.Ready(t, s.app, 1, func(own *pgxpool.Pool) func() error {
				late := s
				late.svc = identity.New(own, s.mails, identity.Config{WebURL: testWebURL, MailDelivery: true, Box: testBox(t)})
				return late.reset(t, nextPassword)
			})
			first, second := dbtest.InOrder(t, s.pool, grant, reset, "SELECT 1 FROM membership WHERE user_id = $1 FOR UPDATE", s.fx.MemberID)
			require.NoError(t, first, "control: it succeeds")
			require.NoError(t, second)
			s.requireNothingLeft(t)
		})
		t.Run(name+" after a reset", func(t *testing.T) {
			s := newPasswordStand(t)
			grant, reset := g.prepare(t, s), s.reset(t, nextPassword)
			first, second := dbtest.InOrder(t, s.pool, reset, grant, "SELECT 1 FROM cli_session WHERE id = $1 FOR UPDATE", s.cli)
			require.NoError(t, first)
			require.EqualError(t, second, g.refused)
			s.requireNothingLeft(t)
		})
	}
}

// TestParallelGrantsDoNotWait: an exchange ends while another one of the same
// user is still open.
func TestParallelGrantsDoNotWait(t *testing.T) {
	s := newPasswordStand(t)
	grant := cliGrants["code exchange"]
	held, other := grant.prepare(t, s), grant.prepare(t, s)
	sessions := func() (n int, err error) {
		err = s.pool.QueryRow(context.Background(), "SELECT count(*) FROM cli_session WHERE user_id = $1", s.fx.MemberID).Scan(&n)
		return n, err
	}
	before, err := sessions()
	require.NoError(t, err)
	first, second := dbtest.InOrder(t, s.pool, held, func() error {
		if err := other(); err != nil {
			return err
		}
		n, err := sessions()
		if err == nil && n != before+1 {
			err = errors.New("the second exchange waited for the first")
		}
		return err
	}, "SELECT 1 FROM oauth_auth_request WHERE id = (SELECT min(id::text)::uuid FROM oauth_auth_request WHERE user_id = $1) FOR UPDATE", s.fx.MemberID)
	require.NoError(t, first)
	require.NoError(t, second)
}

// TestApprovedCodesEndWithAccountChange: a code approved before a reset, or
// before a new password or email set in the browser, gives no CLI session
// afterwards; another user's code does.
func TestApprovedCodesEndWithAccountChange(t *testing.T) {
	for by, set := range map[string]func(*testing.T, passwordStand) error{
		"reset": func(t *testing.T, s passwordStand) error { return s.reset(t, nextPassword)() },
		"change": func(_ *testing.T, s passwordStand) error {
			return s.svc.ChangePassword(principal.With(context.Background(), cookieAs(s.fx, s.fx.MemberID)), oldPassword, nextPassword)
		},
		"email": func(_ *testing.T, s passwordStand) error {
			if _, err := s.svc.UpdateProfile(principal.With(context.Background(), cookieAs(s.fx, s.fx.MemberID)), "Test", "moved@example.test", oldPassword); err != nil {
				return err
			}
			mails := s.mails.Of("email_change")
			_, raw, _ := strings.Cut(mails[len(mails)-1].Data["url"], "/confirm-email/")
			return s.svc.ConfirmEmailChange(context.Background(), raw)
		},
	} {
		t.Run(by, func(t *testing.T) {
			s := newPasswordStand(t)
			code := cliGrants["code exchange"].prepare(t, s)
			device := startDevice(t, s.srv)
			require.NoError(t, s.p.ApproveDeviceCode(t.Context(), cookieAs(s.fx, s.fx.MemberID), device.UserCode))
			otherCode, otherVerifier := login(t, s.stand, s.fx.OtherMemberID)
			otherDevice := startDevice(t, s.srv)
			require.NoError(t, s.p.ApproveDeviceCode(t.Context(), cookieAs(s.fx, s.fx.OtherMemberID), otherDevice.UserCode))

			require.NoError(t, set(t, s))
			require.EqualError(t, code(), "invalid_grant")
			require.EqualError(t, poll(t, s.srv, device.DeviceCode).err(), "access_denied")
			s.requireNothingLeft(t)
			require.NoError(t, exchangeCode(t, s.srv, otherCode, otherVerifier, testRedirect).err(), "another user's code")
			require.NoError(t, poll(t, s.srv, otherDevice.DeviceCode).err(), "another user's device code")
		})
	}
}
