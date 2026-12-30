package identity

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const unfinishedText = "the access of the member is closed, but the removal is not finished, try again: unavailable"

// refer opens a transaction that refers to the membership of user in org, as an access
// request does whose vendor has not answered.
func refer(t *testing.T, s busyStand, org, user uuid.UUID) (end func()) {
	t.Helper()
	tx, err := dbtest.SystemPool(t, s.sys).Begin(t.Context()) // that of s has two connections
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	require.NoError(t, lock("SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR KEY SHARE", org, user)(tx))
	return func() { require.NoError(t, tx.Rollback(context.Background())) }
}

func (s busyStand) events(t *testing.T, action string) int {
	t.Helper()
	return count(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND target_id = $2 AND action = $3", s.a.ID, s.bob.String(), action)
}

// TestRemovalInTwoSteps: an open request of bob holds up the deletion of the membership,
// not the end of the access. The answer says so, however often the call is repeated; the
// event of the first step is written once, and the same call finishes the removal.
func TestRemovalInTwoSteps(t *testing.T) {
	s := newBusyStand(t)
	ctx := t.Context()
	require.Equal(t, principal.RoleMember, roleOf(t, s.sys, s.a.ID, s.bob), "control")
	b := s.rows(t, s.b.ID)
	end := refer(t, s, s.a.ID, s.bob)
	h := NewHandler(s.svc)
	for range 2 {
		begin := time.Now()
		_, err := h.RemoveMember(s.owner, connect.NewRequest(&werbotv1.RemoveMemberRequest{UserId: s.bob.String()}))
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		require.EqualError(t, err, "unavailable: "+unfinishedText)
		assert.Less(t, time.Since(begin), 5*time.Second)
		_, err = s.svc.Membership(ctx, s.a.ID, s.bob)
		require.Error(t, err, "the access is closed")
		assert.Equal(t, 1, s.events(t, "member.deprovision"))
		assert.Zero(t, s.events(t, "member.remove"))
	}
	var data map[string]any
	var actor uuid.UUID
	require.NoError(t, s.sys.QueryRow(ctx, "SELECT data, actor_user_id FROM audit_event WHERE org_id = $1 AND action = 'member.deprovision'", s.a.ID).Scan(&data, &actor))
	assert.Equal(t, map[string]any{"reason": "removed", "source": "ui"}, data)
	assert.Equal(t, s.a.Owner, actor)
	members, _, err := s.svc.ListMembers(s.owner)
	require.NoError(t, err)
	var reasons []string
	for _, m := range members {
		if m.DisabledAt != nil {
			reasons = append(reasons, m.User.ID.String()+" "+m.DisabledReason)
		}
	}
	assert.Equal(t, []string{s.bob.String() + " removed"}, reasons, "the member is still in the list")
	assert.Equal(t, 1, count(t, s.sys, "SELECT count(*) FROM membership WHERE user_id = $1 AND sessions_revoked_at IS NOT NULL", s.bob))

	end()
	require.NoError(t, s.svc.RemoveMember(s.owner, s.bob))
	assert.Zero(t, count(t, s.sys, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, s.bob))
	assert.Equal(t, []int{1, 1}, []int{s.events(t, "member.deprovision"), s.events(t, "member.remove")})
	require.ErrorIs(t, s.svc.RemoveMember(s.owner, s.bob), apperr.ErrNotFound, "nobody is left to remove")
	assert.Equal(t, b, s.rows(t, s.b.ID), "the other organization of bob")
}

// TestRemovalOfDisabledMember: a member whom the identity provider disabled is removed in
// the same two steps, so that the provider cannot enable the member in between.
func TestRemovalOfDisabledMember(t *testing.T) {
	s := newCommonStand(t, 0)
	require.NoError(t, s.svc.RecheckConnectors(t.Context(), time.Hour, 10))
	require.Equal(t, 1, s.events(t, "member.deprovision"))
	var before, after time.Time
	const at = "SELECT disabled_at FROM membership WHERE org_id = $1 AND user_id = $2"
	require.NoError(t, s.sys.QueryRow(t.Context(), at, s.a.ID, s.bob).Scan(&before))
	end := refer(t, s.busyStand, s.a.ID, s.bob)
	require.EqualError(t, s.svc.RemoveMember(s.owner, s.bob), unfinishedText)
	require.NoError(t, s.sys.QueryRow(t.Context(), at, s.a.ID, s.bob).Scan(&after))
	assert.Equal(t, before, after, "disabled since the first time")
	assert.Equal(t, 2, s.events(t, "member.deprovision"))
	end()
	require.NoError(t, s.svc.RemoveMember(s.owner, s.bob))
}

// TestRemovedMemberIsNotLetIn: between the two steps of a removal nothing enables bob or
// lets him in: the Members page, a module, a provider that creates him again, his login
// there with a mapping, its recheck, and an invitation that he accepts. Each is refused in
// clear words and changes nothing. After the removal the provider and the invitation make
// him a member again.
func TestRemovedMemberIsNotLetIn(t *testing.T) {
	svc, pool, q := newTestService(t)
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	alice := seedUser(t, pool, org, "alice", principal.RoleOwner)
	verifyDomain(t, pool, org, "example.com")
	owner, _ := loginCtx(t, svc, "alice")
	raw := invite(owner, t, svc, q, "bob@example.com", principal.RoleAdmin)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	idp := seedProvider(t, pool, org, "main", true)
	ref := linkRef(pool, org, idp, roleRule(principal.RoleAdmin))
	_, err := extLogin(t, svc, ref, externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err, "control: bob signs in")
	_, err = pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other, bob)
	require.NoError(t, err)
	bobAbroad := principal.With(t.Context(), principal.Principal{UserID: bob, OrgID: other, Role: principal.RoleMember})

	s := busyStand{svc: svc, sys: pool, a: dbtest.Tenant{ID: org}, bob: bob}
	end := refer(t, s, org, bob)
	require.EqualError(t, svc.RemoveMember(owner, bob), unfinishedText)
	p, _ := principal.From(owner)
	const text = "the removal of the member is not finished: finish it first"
	accept := func() error {
		_, err := svc.AcceptInvite(bobAbroad, AcceptInput{Token: raw}, "ua")
		return err
	}
	create := func() error {
		_, _, err := provision(t, svc, svc.pool, org, ProvisionInput{Email: "bob@example.com"})
		return err
	}
	login := func() error {
		_, err := extLogin(t, svc, ref, roleIn(externalIn("sub-bob", "bob@example.com"), principal.RoleAdmin))
		return err
	}
	connectors := NewConnectors()
	require.NoError(t, connectors.Add(&fakeConnector{kind: "ldap", recheck: answer(sdk.RecheckResult{Active: true}, nil),
		links: []sdk.ExternalLink{{Ref: ref, UserID: bob, Subject: "sub-bob"}}}))
	svc.cfg.Connectors = connectors
	for name, c := range map[string]struct {
		text string
		run  func() error
	}{
		"members page": {text, func() error { return svc.ReactivateMember(t.Context(), p, bob) }},
		"module": {text, func() error {
			return dbx.InOrg(t.Context(), svc.pool, org, uuid.Nil, func(tx pgx.Tx) error { return svc.Reactivate(t.Context(), tx, org, bob, "scim:1") })
		}},
		"created again":       {text, create},
		"invitation":          {text, accept},
		"login at a provider": {"membership disabled", login},
		"recheck":             {"", func() error { return svc.RecheckConnectors(t.Context(), time.Hour, 10) }},
	} {
		before := s.rows(t, org)
		err := c.run()
		if c.text == "" {
			require.NoError(t, err, name)
		} else {
			require.ErrorContains(t, err, c.text, name)
			assert.Equal(t, before, s.rows(t, org), name)
		}
		_, err = svc.Membership(t.Context(), org, bob)
		require.Error(t, err, name)
	}
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND disabled_reason = 'removed'", org, bob))

	end()
	require.NoError(t, svc.RemoveMember(owner, bob))
	require.NoError(t, accept(), "the invitation is still good")
	assert.Equal(t, principal.RoleAdmin, memberRole(t, pool, org, bob))
	require.NoError(t, svc.RemoveMember(owner, bob))
	require.NoError(t, create())
	assert.Equal(t, principal.RoleMember, memberRole(t, pool, org, bob))
	assert.Equal(t, principal.RoleOwner, memberRole(t, pool, org, alice))
}

// TestSecondStepLeavesNewMember: between the two steps of a removal another call finishes it
// and bob joins again. The second step takes nothing from the new membership.
func TestSecondStepLeavesNewMember(t *testing.T) {
	s := newBusyStand(t)
	before := s.rows(t, s.a.ID)
	p, _ := principal.From(s.owner)
	require.NoError(t, dbx.InOrg(t.Context(), s.app, s.a.ID, s.a.Owner, func(tx pgx.Tx) error { return s.svc.finishRemoval(t.Context(), tx, p, s.bob) }))
	assert.Equal(t, before, s.rows(t, s.a.ID))
}

// TestLeavingInTwoSteps: an admin and an owner remove themselves. The first step takes the
// right away with which they began, and the second one goes on all the same. When it gives
// up, they cannot repeat the call, and another owner finishes it.
func TestLeavingInTwoSteps(t *testing.T) {
	for _, role := range []string{principal.RoleAdmin, principal.RoleOwner} {
		s := newBusyStand(t)
		for _, busy := range []bool{false, true} {
			s.bob = dbtest.User(t, s.sys, s.a.ID, role)
			self := principal.With(t.Context(), principal.Principal{UserID: s.bob, OrgID: s.a.ID, Role: role})
			if busy {
				end := refer(t, s, s.a.ID, s.bob)
				require.EqualError(t, s.svc.RemoveMember(self, s.bob), unfinishedText)
				require.ErrorIs(t, s.svc.RemoveMember(self, s.bob), apperr.ErrPermissionDenied)
				end()
				self = s.owner
			}
			require.NoError(t, s.svc.RemoveMember(self, s.bob))
			assert.Zero(t, count(t, s.sys, "SELECT count(*) FROM membership WHERE user_id = $1", s.bob))
			assert.Equal(t, []int{1, 1}, []int{s.events(t, "member.deprovision"), s.events(t, "member.remove")})
		}
	}
}
