package identity

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// halfDisabled is a stand whose bob is disabled by the first step alone: his sign-ins, open
// sessions, grants and runs are still there.
func halfDisabled(t *testing.T) *deprovStand {
	t.Helper()
	s := newDeprovStand(t)
	require.NoError(t, s.inTx(func(tx pgx.Tx) error {
		return newStore(tx).DisableMembership(t.Context(), dbq.DisableMembershipParams{Reason: ReasonSCIM, OrgID: s.org, UserID: s.bob})
	}))
	disabled, cookies, other, cli := s.state("deprovision")
	require.Equal(t, []any{"scim", 1, 1, 0}, []any{disabled, cookies, other, cli}, "control: the sign-ins are left")
	return s
}

// TestEnablingEndsTheRest: whoever enables bob after the first step of a disabling alone
// ends his sign-ins, sessions, grants and runs first, once each, and only then enables
// him. Nothing of another organization ends. When a part of it fails, he stays disabled.
func TestEnablingEndsTheRest(t *testing.T) {
	for name, enable := range map[string]func(s *deprovStand) error{
		"module": func(s *deprovStand) error {
			return s.inTx(func(tx pgx.Tx) error { return s.svc.Reactivate(context.Background(), tx, s.org, s.bob, "scim:idp-1") })
		},
		"members page": func(s *deprovStand) error {
			return s.svc.ReactivateMember(context.Background(), principal.Principal{UserID: s.alice, OrgID: s.org, Role: principal.RoleOwner}, s.bob)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := halfDisabled(t)
			s.deps.fail = "terminate"
			require.ErrorContains(t, enable(s), "terminate failed")
			disabled, cookies, _, cli := s.state("deprovision")
			assert.Equal(t, []any{"scim", 1, 0}, []any{disabled, cookies, cli}, "nothing changed")
			s.deps.fail, s.deps.calls = "", nil

			require.NoError(t, enable(s))
			disabled, cookies, other, cli := s.state("deprovision")
			assert.Equal(t, []any{"", 0, 1, 2}, []any{disabled, cookies, other, cli}, "enabled, and none of the old sign-ins is left")
			var calls []string
			for _, c := range s.deps.calls {
				calls = append(calls, c.name)
			}
			assert.Equal(t, []string{"access", "runs", "terminate"}, calls)
		})
	}
}

// TestDisablingEndsTheRest: a repeated Deprovision after the first step alone does the rest
// and writes no second event.
func TestDisablingEndsTheRest(t *testing.T) {
	s := halfDisabled(t)
	require.NoError(t, s.deprovision(s.bob, ReasonSCIM, "scim:idp-1"))
	disabled, cookies, other, cli := s.state("deprovision")
	assert.Equal(t, []any{"scim", 0, 1, 2}, []any{disabled, cookies, other, cli})
	assert.Len(t, s.deps.calls, 3)
	assert.Empty(t, s.events("member.deprovision"), "the event belongs to the first step")
}

// TestOpenRequestHoldsNobodyUp: an open request refers to the membership of bob and to that
// of the owner. A change of the role, a sign-out and a disabling do not wait for it. What
// enables bob does, so that nothing that the request leaves behind appears after that; it
// gives up soon, changes nothing and gets through later.
func TestOpenRequestHoldsNobodyUp(t *testing.T) {
	s := newCommonStand(t, 0)
	p := principal.Principal{UserID: s.a.Owner, OrgID: s.a.ID, Role: principal.RoleOwner}
	inA := func(fn func(tx pgx.Tx) error) error { return dbx.InOrg(t.Context(), s.app, s.a.ID, p.UserID, fn) }
	refer(t, s.busyStand, s.a.ID, s.a.Owner)
	end := refer(t, s.busyStand, s.a.ID, s.bob)
	begin := time.Now()
	require.NoError(t, s.svc.UpdateMemberRole(s.owner, s.bob, principal.RoleAdmin))
	require.NoError(t, s.svc.RevokeUserSessions(t.Context(), s.a.ID, s.bob, "idp"))
	require.NoError(t, inA(func(tx pgx.Tx) error { return s.svc.RevokeSessions(t.Context(), tx, s.a.ID, s.bob, ReasonIdP) }))
	require.NoError(t, inA(func(tx pgx.Tx) error { return s.svc.Deprovision(t.Context(), tx, s.a.ID, s.bob, ReasonSCIM, "scim:1") }))
	assert.Less(t, time.Since(begin), 2*time.Second)

	before := s.rows(t, s.a.ID)
	begin = time.Now()
	_, err := NewHandler(s.svc).ReactivateMember(s.owner, connect.NewRequest(&werbotv1.ReactivateMemberRequest{UserId: s.bob.String()}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.EqualError(t, err, "unavailable: busy, try again later")
	assert.Less(t, time.Since(begin), 2*time.Second)
	assert.Equal(t, before, s.rows(t, s.a.ID))
	end()
	require.NoError(t, s.svc.ReactivateMember(t.Context(), p, s.bob))
	assert.Equal(t, 1, s.events(t, "member.reactivate"))
}
