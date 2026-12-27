package identity

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestMemberGoesWithoutAnswer: whether an owner can sign in is no question about a member who
// is no owner, so a connector that cannot answer holds up the change of owners only.
func TestMemberGoesWithoutAnswer(t *testing.T) {
	s := newOwnerStand(t, &formConnectorFake{kind: "corporate"})
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	s.exec(t, "UPDATE idp_oidc SET enabled = false WHERE id = $1", s.idp)
	require.ErrorIs(t, s.svc.UpdateMemberRole(s.as(s.alice), s.bob, principal.RoleAdmin), sdk.ErrNotSupported, "an owner")
	require.ErrorIs(t, s.svc.RemoveMember(s.as(s.alice), s.bob), sdk.ErrNotSupported, "an owner")
	require.NoError(t, s.svc.UpdateMemberRole(s.as(s.alice), s.joe, principal.RoleAdmin))
	require.NoError(t, s.svc.RemoveMember(s.as(s.alice), s.joe))
}

// TestHomeOfTheOwnerWhoGoes: the verified home of the owner who goes is no way in for the
// others; that of an owner who stays is.
func TestHomeOfTheOwnerWhoGoes(t *testing.T) {
	s := newOwnerStand(t)
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	s.exec(t, "UPDATE idp_oidc SET enabled = false WHERE id = $1", s.idp)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b, s.bob)
	s.verify(t, s.b)
	require.ErrorIs(t, s.svc.UpdateMemberRole(s.as(s.alice), s.bob, principal.RoleAdmin), ErrNoOwnerSignIn)
	require.NoError(t, s.svc.UpdateMemberRole(s.as(s.bob), s.alice, principal.RoleAdmin), "control: bob stays")
}

// TestAccountOfOwnerOfSeveral: the account of an owner stays when one organization of several
// would be left without an owner who can sign in, whichever it is.
func TestAccountOfOwnerOfSeveral(t *testing.T) {
	s := newOwnerStand(t)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", s.b, s.bob)
	for name, tc := range map[string]string{"the first": s.idp.String(), "the second": s.idpB.String()} {
		s.exec(t, "UPDATE idp_oidc SET enabled = (id <> $1::uuid)", tc)
		require.ErrorIs(t, s.svc.RequestAccountDeletion(s.as(s.bob)), ErrNoOwnerSignIn, name)
	}
	s.exec(t, "UPDATE idp_oidc SET enabled = true")
	require.NoError(t, s.svc.RequestAccountDeletion(s.as(s.bob)), "control: both have a provider")
}

// TestOperatorInviteWaitsForOwners: the command waits for a change of the owners and sees it.
func TestOperatorInviteWaitsForOwners(t *testing.T) {
	s := newLockedOutStand(t)
	err := lockedDuring(t, s.pool, func() error { _, err := s.invite("nina@example.com"); return err }, "",
		func(tx pgx.Tx) error {
			if _, err := lockOwners(t.Context(), newStore(tx), s.org, s.joe); err != nil {
				return err
			}
			_, err := tx.Exec(t.Context(), "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2", s.org, s.joe)
			return err
		}, func(pgx.Tx) error { return nil })
	require.ErrorIs(t, err, errOwnerSignsIn, "joe has a password")
	assert.Empty(t, s.mails.Sent())
}

// TestOperatorInviteDisabledSession: a session that a disabled owner has left opens nothing,
// so it does not stand in the way.
func TestOperatorInviteDisabledSession(t *testing.T) {
	s := newLockedOutStand(t)
	s.exec(t, "INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES ('x', $1, $2, now() + interval '1 hour')", s.alice, s.org)
	_, err := s.invite("nina@example.com")
	require.ErrorIs(t, err, errOwnerSignedIn, "control")
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.org, s.alice)
	_, err = s.invite("nina@example.com")
	require.NoError(t, err)
}

// TestOperatorInviteFullPlanUnknown: a full plan lets the invited owner in only when it is
// known that no owner can sign in.
func TestOperatorInviteFullPlanUnknown(t *testing.T) {
	s, plan := newLockedOutStand(t), newPlannedService(t)
	plan.allow[s.org] = 1
	s.svc.cfg.PlanLimits = limits.New(plan.plans)
	_, err := s.invite("nina@example.com")
	require.NoError(t, err)
	in := AcceptInput{Token: strings.TrimPrefix(s.mails.Of("invite")[0].Data["url"], inviteURLPrefix), Login: "nina", Name: "Nina", Password: testPassword}
	s.conn.err = errors.New("no answer")
	_, err = s.svc.AcceptInvite(t.Context(), in, "test")
	require.ErrorIs(t, err, s.conn.err)
	s.conn.err = nil
	_, err = s.svc.AcceptInvite(t.Context(), in, "test")
	require.NoError(t, err)
}
