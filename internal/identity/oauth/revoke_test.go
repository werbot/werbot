package oauth_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// newRevokeStand is a passwordStand whose service can deprovision.
func newRevokeStand(t *testing.T) passwordStand {
	t.Helper()
	s := newPasswordStand(t)
	canDeprovision(s.svc)
	return s
}

func canDeprovision(svc *identity.Service) {
	noop := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	svc.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: noop, EndAgentRuns: noop, EndSessionRuns: endRunsOf,
		TerminateSessions: func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID, string) (int, int, error) { return 0, 0, nil }})
}

// ready is end for dbtest.InOrder behind a grant, which waits for half a second at most: it
// has started before the grant and goes on from its first connection.
func (s passwordStand) ready(t *testing.T, end func(passwordStand) error) func() error {
	t.Helper()
	return dbtest.Ready(t, s.app, 1, func(own *pgxpool.Pool) func() error {
		late := s
		late.app, late.svc = own, identity.New(own, s.mails, identity.Config{WebURL: testWebURL, MailDelivery: true, Box: testBox(t)})
		canDeprovision(late.svc)
		return func() error { return end(late) }
	})
}

// inOrg runs fn as a module's Host.InOrg does: as werbot_app in fx's organization.
func (s passwordStand) inOrg(fn func(context.Context, pgx.Tx) error) error {
	ctx := context.Background()
	return dbx.InOrg(ctx, s.app, s.fx.OrgID, uuid.Nil, func(tx pgx.Tx) error { return fn(ctx, tx) })
}

func (s passwordStand) removeMember() error {
	return s.svc.RemoveMember(principal.With(context.Background(), cookieAs(s.fx, s.fx.OwnerID)), s.fx.MemberID)
}

// sessionEnds are the ways someone else ends the member's sessions in the
// organization. All run as werbot_app, which sees neither codes nor requests.
var sessionEnds = map[string]func(passwordStand) error{
	"revoke": func(s passwordStand) error {
		return s.inOrg(func(ctx context.Context, tx pgx.Tx) error {
			return s.svc.RevokeSessions(ctx, tx, s.fx.OrgID, s.fx.MemberID, identity.ReasonSSF)
		})
	},
	"refused by the provider": func(s passwordStand) error {
		return s.svc.RevokeUserSessions(context.Background(), s.fx.OrgID, s.fx.MemberID, "idp")
	},
	"deprovision": func(s passwordStand) error {
		return s.inOrg(func(ctx context.Context, tx pgx.Tx) error {
			return s.svc.Deprovision(ctx, tx, s.fx.OrgID, s.fx.MemberID, identity.ReasonSCIM, "scim:x")
		})
	},
}

// TestApprovedCodesEndWithRevoke: codes approved before the member's sessions
// in the organization end give no CLI session, also after a reactivation.
// Those of the same user in another organization and of a colleague do.
func TestApprovedCodesEndWithRevoke(t *testing.T) {
	for by, end := range sessionEnds {
		t.Run(by, func(t *testing.T) {
			s := newRevokeStand(t)
			code, mcpCode := cliGrants["code exchange"].prepare(t, s), cliGrants["MCP code exchange"].prepare(t, s)
			device := cliGrants["device code exchange"].prepare(t, s)

			away := cookieAs(s.fx, s.fx.MemberID)
			away.OrgID, away.SessionID = dbtest.Org(t, s.pool), uuid.New()
			exec(t, s.stand, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", away.OrgID, away.UserID)
			exec(t, s.stand, `INSERT INTO user_session (id, token_hash, user_id, org_id, expires_at)
				VALUES ($1, '\x01', $2, $3, now() + interval '1 day')`, away.SessionID, away.UserID, away.OrgID)
			awayDevice := startDevice(t, s.srv)
			require.NoError(t, s.p.ApproveDeviceCode(t.Context(), away, awayDevice.UserCode))
			colleagueCode, verifier := login(t, s.stand, s.fx.OtherMemberID)

			require.NoError(t, end(s))
			if by == "deprovision" {
				require.NoError(t, s.inOrg(func(ctx context.Context, tx pgx.Tx) error {
					return s.svc.Reactivate(ctx, tx, s.fx.OrgID, s.fx.MemberID, "scim:x")
				}))
			}
			require.EqualError(t, code(), "invalid_grant")
			require.EqualError(t, mcpCode(), "invalid_grant")
			require.EqualError(t, device(), "access_denied")
			assert.Zero(t, count(t, s.stand, "oauth_auth_request WHERE user_id = $1", s.fx.MemberID))
			assert.Zero(t, count(t, s.stand, "cli_session WHERE user_id = $1 AND revoked_at IS NULL", s.fx.MemberID))
			require.NoError(t, poll(t, s.srv, awayDevice.DeviceCode).err(), "the other organization")
			require.NoError(t, exchangeCode(t, s.srv, colleagueCode, verifier, testRedirect).err(), "a colleague")
		})
	}
}

// TestCLIGrantDuringRevoke: an approval, an exchange or a new agent profile
// that meets a revoke leaves no CLI session, whichever commits first.
func TestCLIGrantDuringRevoke(t *testing.T) {
	for by, end := range sessionEnds {
		for name, g := range cliGrants {
			t.Run(name+" before: "+by, func(t *testing.T) {
				s := newRevokeStand(t)
				grant := g.prepare(t, s)
				first, second := dbtest.InOrder(t, s.pool, grant, s.ready(t, end),
					"SELECT 1 FROM organization WHERE id = $1 FOR UPDATE", s.fx.OrgID)
				require.NoError(t, first, "control: it succeeds")
				require.NoError(t, second)
				s.requireNothingLeft(t)
			})
			t.Run(name+" after: "+by, func(t *testing.T) {
				s := newRevokeStand(t)
				grant := g.prepare(t, s)
				first, second := dbtest.InOrder(t, s.pool, func() error { return end(s) }, grant,
					"SELECT 1 FROM cli_session WHERE id = $1 FOR UPDATE", s.cli)
				require.NoError(t, first)
				require.EqualError(t, second, g.refused)
				s.requireNothingLeft(t)
			})
		}
	}
}

// TestApprovalDuringLogout: an approval waits for a logout of its session and
// is refused as any request without one; the code stays pending.
func TestApprovalDuringLogout(t *testing.T) {
	s := newRevokeStand(t)
	cliGrants["device code exchange"].prepare(t, s) // approved in the same session: the logout stops at it
	dr := startDevice(t, s.srv)
	browser := cookieAs(s.fx, s.fx.MemberID)
	first, second := dbtest.InOrder(t, s.pool, func() error {
		return s.svc.Logout(principal.With(context.Background(), browser))
	}, func() error { return s.p.ApproveDeviceCode(context.Background(), browser, dr.UserCode) },
		"SELECT 1 FROM oauth_device_code WHERE user_id = $1 FOR UPDATE", s.fx.MemberID)
	require.NoError(t, first)
	require.ErrorIs(t, second, apperr.ErrUnauthenticated)
	assert.Equal(t, "pending", deviceStatus(t, s.stand, dr.UserCode))
}

// exchanges are the cliGrants that end in a CLI session at the token endpoint.
var exchanges = []string{"code exchange", "MCP code exchange", "device code exchange"}

// TestExchangeDuringMemberRemoval: the exchange locks the membership before
// the code, as the removal of the member reaches it: no deadlock.
func TestExchangeDuringMemberRemoval(t *testing.T) {
	for _, name := range exchanges {
		g := cliGrants[name]
		t.Run(name+" before the removal", func(t *testing.T) {
			s := newRevokeStand(t)
			grant := g.prepare(t, s)
			first, second := dbtest.InOrder(t, s.pool, grant, s.ready(t, passwordStand.removeMember), "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE", s.fx.OrgID)
			require.NoError(t, first, "control: it succeeds")
			require.NoError(t, second)
			s.requireNothingLeft(t)
		})
		t.Run(name+" after the removal", func(t *testing.T) {
			s := newRevokeStand(t)
			grant := g.prepare(t, s)
			first, second := dbtest.InOrder(t, s.pool, s.removeMember, grant, "SELECT 1 FROM agent WHERE id = $1 FOR UPDATE", s.agents.agentID)
			require.NoError(t, first)
			require.EqualError(t, second, "invalid_grant")
			s.requireNothingLeft(t)
		})
	}
}

// TestExchangeDisabledMember: a member disabled in the organization of the code
// gets no CLI session even for a code whose approving session is still there,
// and no new agent profile, though enabled in another organization; the
// refusal spends no code.
func TestExchangeDisabledMember(t *testing.T) {
	grants := map[string]string{"agent profile": apperr.ErrUnauthenticated.Error()}
	for _, name := range exchanges {
		grants[name] = "invalid_grant"
	}
	for name, refused := range grants {
		t.Run(name, func(t *testing.T) {
			s := newRevokeStand(t)
			exec(t, s.stand, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", dbtest.Org(t, s.pool), s.fx.MemberID)
			grant := cliGrants[name].prepare(t, s)
			sessions := func() int { return count(t, s.stand, "cli_session WHERE user_id = $1", s.fx.MemberID) }
			before := sessions()
			const set = `UPDATE membership SET disabled_at = CASE WHEN $3 THEN now() END,
				disabled_reason = CASE WHEN $3 THEN 'scim' END WHERE user_id = $1 AND org_id = $2`
			exec(t, s.stand, set, s.fx.MemberID, s.fx.OrgID, true)
			require.EqualError(t, grant(), refused)
			assert.Equal(t, before, sessions())
			exec(t, s.stand, set, s.fx.MemberID, s.fx.OrgID, false)
			require.NoError(t, grant(), "control: enabled again")
			assert.Equal(t, before+1, sessions())
		})
	}
}
