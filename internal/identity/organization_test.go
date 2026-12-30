package identity

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// asInstance runs fn in a transaction as internal/instance does.
func asInstance(ctx context.Context, svc *Service, fn func(pgx.Tx) error) error {
	return dbx.System(ctx, svc.pool, dbx.ReasonInstance, fn)
}

// createOrg runs CreateOrganization in its own transaction.
func createOrg(t *testing.T, svc *Service, name string, owner uuid.UUID) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, asInstance(t.Context(), svc, func(tx pgx.Tx) (err error) {
		id, err = svc.CreateOrganization(t.Context(), tx, name, owner)
		return err
	}))
	return id
}

// deleteUser runs DeleteUser in its own transaction.
func deleteUser(ctx context.Context, svc *Service, email string) (id uuid.UUID, err error) {
	err = asInstance(ctx, svc, func(tx pgx.Tx) (err error) {
		id, err = svc.DeleteUser(ctx, tx, email)
		return err
	})
	return id, err
}

// TestSetupUsesCreateOrganization: setup leaves the rows CreateOrganization
// makes for an owner, and one audit event, auth.setup.
func TestSetupUsesCreateOrganization(t *testing.T) {
	svc, pool, _ := newTestService(t)
	in := setupInput("owner@example.com", "owner")
	token, err := svc.Setup(t.Context(), in, "test")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	second := createOrg(t, svc, "Second", p.UserID)

	for name, org := range map[string]uuid.UUID{in.OrganizationName: p.OrgID, "Second": second} {
		assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM organization WHERE id = $1 AND name = $2", org, name), name)
		assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM org_setting WHERE org_id = $1", org), name)
		assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", org), name)
		assert.Equal(t, principal.RoleOwner, memberRole(t, pool, org, p.UserID), name)
	}
	assert.Equal(t, []string{"auth.setup"}, dbtest.AuditActions(t, pool), "the caller of CreateOrganization audits")
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND actor_user_id = $2", p.OrgID, p.UserID))
}

// TestInviteOwner: an instance admin, no member of the new organization,
// invites its owner; whoever accepts becomes the owner, not an instance admin.
func TestInviteOwner(t *testing.T) {
	svc, pool, q := newTestService(t)
	alice := seedUser(t, pool, seedOrg(t, pool, "Acme"), "alice", principal.RoleMember)
	setInstanceAdmin(t, pool, alice, true)
	ctx, _ := loginCtx(t, svc, "alice")
	org := createOrg(t, svc, "New", uuid.Nil)
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", org), "no owner yet")
	inviteOwner := func(ctx context.Context, org uuid.UUID) error {
		return asInstance(ctx, svc, func(tx pgx.Tx) error { return svc.InviteOwner(ctx, tx, org, " Bob@Example.com ") })
	}

	require.NoError(t, inviteOwner(ctx, org))
	require.Len(t, q.Sent(), 1)
	mail := q.Sent()[0]
	raw, ok := strings.CutPrefix(mail.Data["url"], inviteURLPrefix)
	require.True(t, ok, mail.Data["url"])
	assert.Equal(t, dbtest.Mail{To: "bob@example.com", Template: "invite",
		Data: map[string]string{"url": mail.Data["url"], "org": "New", "inviter": "alice"}}, mail)
	var actor uuid.UUID
	var data map[string]any
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT actor_user_id, data FROM audit_event WHERE action = 'member.invite' AND org_id = $1", org).Scan(&actor, &data))
	assert.Equal(t, alice, actor)
	assert.Equal(t, map[string]any{"email": "bob@example.com", "role": "owner"}, data)

	token, err := svc.AcceptInvite(t.Context(), AcceptInput{Token: raw, Login: "bob", Name: "Bob", Password: testPassword}, "test")
	require.NoError(t, err)
	bob, err := svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	assert.Equal(t, org, bob.OrgID)
	assert.Equal(t, principal.RoleOwner, bob.Role)
	assert.False(t, bob.InstanceAdmin)
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", org), "the instance admin joins nothing")

	assert.ErrorIs(t, inviteOwner(ctx, org), apperr.ErrAlreadyExists)
	assert.ErrorIs(t, inviteOwner(ctx, uuid.New()), apperr.ErrNotFound)
	assert.ErrorIs(t, inviteOwner(t.Context(), org), apperr.ErrUnauthenticated)
	assert.Len(t, q.Sent(), 1, "a refused invitation sends nothing")
}

// TestDeleteUser: the account goes with its memberships and sessions in
// every organization; the only owner of one and an unknown email are refused.
func TestDeleteUser(t *testing.T) {
	svc, pool, _ := newTestService(t)
	acme, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	alice := seedUser(t, pool, acme, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, acme, "bob", principal.RoleAdmin)
	join(t, pool, other, bob, principal.RoleMember)
	sessionIn(t, svc, pool, bob, acme)
	sessionIn(t, svc, pool, bob, other)

	id, err := deleteUser(t.Context(), svc, " Bob@Example.com ")
	require.NoError(t, err)
	assert.Equal(t, bob, id)
	for _, table := range []string{"users WHERE id", "membership WHERE user_id", "user_session WHERE user_id"} {
		assert.Zero(t, count(t, pool, "SELECT count(*) FROM "+table+" = $1", bob), table)
	}

	_, err = deleteUser(t.Context(), svc, "bob@example.com")
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	_, err = deleteUser(t.Context(), svc, "alice@example.com")
	assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "sole owner of an organization")
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1", alice))
}

// TestDeleteUserAudit: each organization that loses the member has one
// member.remove of the system, without a trace of the instance admin; any
// other organization, a refused deletion and a self-deletion have none.
func TestDeleteUserAudit(t *testing.T) {
	s := newAdminStand(t) // Acme: owner, alice, bob
	carol := seedUser(t, s.pool, s.org, "carol", principal.RoleMember)
	second, third := seedOrg(t, s.pool, "Second"), seedOrg(t, s.pool, "Third")
	join(t, s.pool, second, carol, principal.RoleOwner)
	type event struct {
		Org             uuid.UUID
		Actor           *uuid.UUID
		Kind            string
		Target, Subject string
		IP              *netip.Addr
		Data            map[string]any
	}
	removals := func() []event {
		t.Helper()
		rows, err := s.pool.Query(t.Context(), `SELECT org_id, actor_user_id, actor_kind, target_type, target_id, ip, data
			FROM audit_event WHERE action = 'member.remove'`)
		require.NoError(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
		require.NoError(t, err)
		return out
	}

	_, err := deleteUser(s.ctx, s.svc, "carol@example.com")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "the only owner of Second")
	assert.Empty(t, removals(), "a refused deletion")

	join(t, s.pool, second, seedUser(t, s.pool, third, "dave", principal.RoleOwner), principal.RoleOwner)
	_, err = deleteUser(s.ctx, s.svc, "carol@example.com")
	require.NoError(t, err)
	want := event{Kind: "system", Target: "user", Subject: carol.String(), Data: map[string]any{"reason": "account_deleted"}}
	inAcme, inSecond := want, want
	inAcme.Org, inSecond.Org = s.org, second
	assert.ElementsMatch(t, []event{inAcme, inSecond}, removals())

	require.NoError(t, s.svc.ConfirmAccountDeletion(s.ctx, s.confirm))
	assert.Len(t, removals(), 2, "a self-deletion keeps its own audit")
}

// adminStand is an organization with an owner, the instance admin alice and
// the second instance admin bob; confirm is alice's live deletion token.
type adminStand struct {
	svc        *Service
	pool       *pgxpool.Pool
	org        uuid.UUID
	alice, bob uuid.UUID
	ctx        context.Context
	confirm    string
}

func newAdminStand(t *testing.T) adminStand {
	t.Helper()
	svc, pool, q := newTestService(t)
	s := adminStand{svc: svc, pool: pool, org: seedOrg(t, pool, "Acme")}
	seedUser(t, pool, s.org, "owner", principal.RoleOwner)
	s.alice = seedUser(t, pool, s.org, "alice", principal.RoleMember)
	s.bob = seedUser(t, pool, s.org, "bob", principal.RoleMember)
	setInstanceAdmin(t, pool, s.alice, true)
	setInstanceAdmin(t, pool, s.bob, true)
	s.ctx, _ = loginCtx(t, svc, "alice")
	s.confirm = deletionToken(s.ctx, t, svc, q) // control: with two admins the request passes
	return s
}

// TestLastInstanceAdmin: no path deletes the account of an instance admin
// when no other one can sign in; an admin without an enabled membership does
// not count. With a second one each path works.
func TestLastInstanceAdmin(t *testing.T) {
	paths := map[string]func(adminStand) error{
		"request": func(s adminStand) error { return s.svc.RequestAccountDeletion(s.ctx) },
		"confirm": func(s adminStand) error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) },
		"delete": func(s adminStand) error {
			_, err := deleteUser(s.ctx, s.svc, "alice@example.com")
			return err
		},
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			s := newAdminStand(t)
			set := func(query string) {
				t.Helper()
				tag, err := s.pool.Exec(t.Context(), query, s.bob)
				require.NoError(t, err)
				require.EqualValues(t, 1, tag.RowsAffected())
			}
			refused := func(why string) {
				t.Helper()
				err := path(s)
				assert.ErrorIs(t, err, apperr.ErrFailedPrecondition, why)
				assert.ErrorContains(t, err, "last instance admin", why)
				assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1", s.alice), why)
			}

			set("UPDATE users SET instance_admin = false WHERE id = $1")
			refused("the only instance admin")
			set("UPDATE users SET instance_admin = true WHERE id = $1")
			set("UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE user_id = $1")
			refused("the other one is disabled everywhere")
			set("DELETE FROM membership WHERE user_id = $1")
			refused("the other one has no organization")
			other := seedOrg(t, s.pool, "Other")
			join(t, s.pool, other, s.bob, principal.RoleMember)
			in := func(query string) {
				t.Helper()
				_, err := s.pool.Exec(t.Context(), query, other)
				require.NoError(t, err)
			}
			in("UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1")
			refused("the organization of the other one is deleted")
			in("UPDATE organization SET state = 'suspended', purge_after = NULL WHERE id = $1")
			in("UPDATE org_setting SET sso_enforced = true WHERE org_id = $1")
			refused("the provider binds the other one to the organization")
			in("UPDATE membership SET role = 'owner' WHERE org_id = $1")
			assert.NoError(t, path(s), "a second instance admin can sign in")
		})
	}
}

// TestLastInstanceAdminConcurrent: two instance admins of different
// organizations go at the same time; the second deletion waits for the first
// and is refused.
func TestLastInstanceAdminConcurrent(t *testing.T) {
	s := newAdminStand(t)
	_, err := s.pool.Exec(t.Context(), "UPDATE membership SET org_id = $1 WHERE user_id = $2", seedOrg(t, s.pool, "Other"), s.bob)
	require.NoError(t, err)

	err = lockedDuring(t, s.pool, func() error { return s.svc.ConfirmAccountDeletion(s.ctx, s.confirm) }, "the first deletion ends",
		func(tx pgx.Tx) error { _, err := s.svc.DeleteUser(t.Context(), tx, "bob@example.com"); return err },
		func(pgx.Tx) error { return nil })
	assert.ErrorContains(t, err, "last instance admin")
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE instance_admin"))
}

// TestDeleteAccountIgnoresInstanceAdmins: the guard is for instance admins
// only: anyone else goes while the only one stays, and waits for neither
// the installation nor an admin row.
func TestDeleteAccountIgnoresInstanceAdmins(t *testing.T) {
	s := newAdminStand(t)
	setInstanceAdmin(t, s.pool, s.bob, false)
	held, err := s.pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // a lock probe
	require.NoError(t, lock("SELECT 1 FROM users WHERE id = $1 FOR UPDATE", s.alice)(held))
	require.NoError(t, lock("SELECT 1 FROM installation FOR UPDATE")(held))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	id, err := deleteUser(ctx, s.svc, "bob@example.com")
	require.NoError(t, err)
	assert.Equal(t, s.bob, id)
}
