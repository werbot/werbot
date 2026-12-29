package instance_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// inSystem runs fn as the callers of the functions for children do.
func inSystem(t *testing.T, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	t.Helper()
	return dbx.System(t.Context(), pool, dbx.ReasonModule, func(tx pgx.Tx) error { return fn(t.Context(), tx) })
}

func setParent(t *testing.T, pool *pgxpool.Pool, org, parent uuid.UUID) error {
	t.Helper()
	return inSystem(t, pool, func(ctx context.Context, tx pgx.Tx) error { return instance.SetParent(ctx, tx, org, parent) })
}

// parentOf is organization.parent_id of org, nil without one.
func parentOf(t *testing.T, pool *pgxpool.Pool, org uuid.UUID) (parent *uuid.UUID) {
	t.Helper()
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(t.Context(), "SELECT parent_id FROM organization WHERE id = $1", org).Scan(&parent))
	return parent
}

func assertCheckViolation(t *testing.T, err error, text, why string) {
	t.Helper()
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe, why)
	assert.Equal(t, "23514", pe.Code, why)
	assert.Equal(t, text, pe.Message, why)
}

// TestSetParent: a new organization becomes a child once; the refusals change nothing,
// also not in B with a child of its own.
func TestSetParent(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, c := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "c")
	b := dbtest.NewTenant(t, pool, "b")
	d := dbtest.NewChildTenant(t, pool, b.ID, "d")
	before := []map[string]int{dbtest.Rows(t, pool, b.ID), dbtest.Rows(t, pool, d.ID)}

	require.NoError(t, setParent(t, pool, c.ID, a.ID))
	assert.Equal(t, &a.ID, parentOf(t, pool, c.ID))

	assert.ErrorIs(t, setParent(t, pool, c.ID, b.ID), apperr.ErrNotFound, "it has a parent")
	assert.Equal(t, &a.ID, parentOf(t, pool, c.ID))
	assert.ErrorIs(t, setParent(t, pool, uuid.New(), a.ID), apperr.ErrNotFound, "unknown")
	const oneLevel = "organization hierarchy is one level"
	assertCheckViolation(t, setParent(t, pool, a.ID, c.ID), oneLevel, "a parent below its child")
	assertCheckViolation(t, setParent(t, pool, a.ID, b.ID), oneLevel, "a parent below another one")
	assertCheckViolation(t, setParent(t, pool, a.ID, uuid.New()), oneLevel, "an unknown parent")
	assert.Nil(t, parentOf(t, pool, a.ID))
	assert.Equal(t, &b.ID, parentOf(t, pool, d.ID))
	assert.Equal(t, before, []map[string]int{dbtest.Rows(t, pool, b.ID), dbtest.Rows(t, pool, d.ID)}, "rows of B and its child")
}

// TestChildren: the parent sees its own children by name; every organization that is not
// its child gets one answer.
func TestChildren(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	second, first := dbtest.NewChildTenant(t, pool, a.ID, "second"), dbtest.NewChildTenant(t, pool, a.ID, "first")
	foreign := dbtest.NewChildTenant(t, pool, b.ID, "foreign")
	exec("UPDATE org_setting SET msp_access = 'standing' WHERE org_id = $1", second.ID)
	exec("UPDATE organization SET state = 'suspended' WHERE id = $1", second.ID)
	exec("DELETE FROM org_setting WHERE org_id = $1", foreign.ID)

	list := func(parent uuid.UUID) (out []instance.Child) {
		t.Helper()
		require.NoError(t, inSystem(t, pool, func(ctx context.Context, tx pgx.Tx) (err error) {
			out, err = instance.Children(ctx, tx, parent)
			return err
		}))
		for i := range out {
			assert.False(t, out[i].CreatedAt.IsZero())
			out[i].CreatedAt = time.Time{}
		}
		return out
	}
	get := func(parent, id uuid.UUID) (c instance.Child, err error) {
		t.Helper()
		err = inSystem(t, pool, func(ctx context.Context, tx pgx.Tx) (err error) {
			c, err = instance.GetChild(ctx, tx, parent, id)
			return err
		})
		return c, err
	}
	assert.Equal(t, []instance.Child{
		{ID: first.ID, Name: first.Name, State: "active", Owned: true, MSPAccess: "approval"},
		{ID: second.ID, Name: second.Name, State: "suspended", Owned: true, MSPAccess: "standing"},
	}, list(a.ID))
	assert.Equal(t, []instance.Child{{ID: foreign.ID, Name: foreign.Name, State: "active", Owned: true, MSPAccess: "approval"}},
		list(b.ID), "without settings")
	assert.Empty(t, list(first.ID))

	got, err := get(a.ID, second.ID)
	require.NoError(t, err)
	assert.Equal(t, second.Name, got.Name)
	for why, id := range map[string]uuid.UUID{"the parent itself": a.ID, "another parent": b.ID, "a child of another parent": foreign.ID,
		"unknown": uuid.New(), "nil": uuid.Nil} {
		_, err := get(a.ID, id)
		assert.ErrorIs(t, err, apperr.ErrNotFound, why)
		assert.EqualError(t, err, "organization not found: not found", why)
	}

	exec("UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1", second.ID)
	assert.Equal(t, "pending_deletion", list(a.ID)[1].State)
	exec("UPDATE organization SET purge_started_at = now() WHERE id = $1", second.ID)
	assert.Equal(t, "purging", list(a.ID)[1].State)
	got, err = get(a.ID, second.ID)
	require.NoError(t, err)
	assert.Equal(t, "purging", got.State)

	exec("DELETE FROM membership WHERE org_id = $1 AND role = 'owner'", first.ID)
	_, request := dbtest.NewSupport(t, pool, first)
	dbtest.GrantSupport(t, pool, request)
	assert.False(t, list(a.ID)[0].Owned, "an admin, a member and a temporary admin")
	exec("UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id = $1", second.ID)
	assert.True(t, list(a.ID)[1].Owned, "a disabled owner")
}

// TestChildStaysChild: nobody detaches a child or gives it to another parent, and the
// methods of the core that create organizations make no child.
func TestChildStaysChild(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	child, foreign := s.NewChildOrg(t, a.ID, "child"), s.NewChildOrg(t, b.ID, "foreign")
	for desc, change := range map[string]func(sql string, args ...any) error{
		"werbot_system": func(sql string, args ...any) error {
			return inSystem(t, s.Pool, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, sql, args...); return err })
		},
		"werbot_app": func(sql string, args ...any) error {
			return dbx.InOrg(t.Context(), s.Pool, child.ID, child.Owner, func(tx pgx.Tx) error {
				_, err := tx.Exec(t.Context(), sql, args...)
				return err
			})
		},
	} {
		require.NoError(t, change("UPDATE organization SET parent_id = parent_id WHERE id = $1", child.ID), desc+": control")
		const keeps = "an organization keeps its parent"
		assertCheckViolation(t, change("UPDATE organization SET parent_id = NULL WHERE id = $1", child.ID), keeps, desc+": detached")
		assertCheckViolation(t, change("UPDATE organization SET parent_id = $2 WHERE id = $1", child.ID, b.ID), keeps, desc+": another parent")
	}
	assert.Equal(t, &a.ID, parentOf(t, s.Pool, child.ID))
	assert.Equal(t, &b.ID, parentOf(t, s.Pool, foreign.ID))

	children := s.count(t, "organization WHERE parent_id IS NOT NULL")
	s.letUsersCreate(t)
	// a.Admin is an admin of a parent, foreign.Owner the owner of a child
	for _, hc := range []*http.Client{s.Client, s.ClientAs(t, a, a.Admin), s.ClientAs(t, foreign, foreign.Owner)} {
		assert.Nil(t, parentOf(t, s.Pool, s.made(t, hc, "Own")))
	}
	res, err := s.api.CreateOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{
		Name: "Customer", OwnerEmail: "customer@example.test"}))
	require.NoError(t, err)
	assert.Empty(t, res.Msg.GetOrganization().GetParentId())
	assert.Equal(t, children, s.count(t, "organization WHERE parent_id IS NOT NULL"))
}

// TestListOrganizationsParent: an instance admin sees whose child an organization is.
func TestListOrganizationsParent(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	child := s.NewChildOrg(t, a.ID, "child")
	res, err := s.api.ListOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
	require.NoError(t, err)
	got := map[string]string{}
	for _, o := range res.Msg.GetOrganizations() {
		got[o.GetId()] = o.GetParentId()
	}
	assert.Equal(t, map[string]string{s.OrgID.String(): "", a.ID.String(): "", b.ID.String(): "", child.ID.String(): a.ID.String()}, got)
}

// TestChildQuotaFirstOwner: a quota of no people does not keep the first owner out of a
// child, but everybody after.
func TestChildQuotaFirstOwner(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	res, err := s.api.CreateOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{
		Name: "Child", OwnerEmail: "first@example.test"}))
	require.NoError(t, err)
	child := uuid.MustParse(res.Msg.GetOrganization().GetId())
	require.NoError(t, inSystem(t, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := instance.SetParent(ctx, tx, child, a.ID); err != nil {
			return err
		}
		return limits.Set(ctx, tx, child, sdk.LimitActiveHumans, 0, "msp:test")
	}))
	_, err = werbotv1connect.NewMemberServiceClient(http.DefaultClient, s.URL).AcceptInvite(t.Context(), connect.NewRequest(&werbotv1.AcceptInviteRequest{
		Token: s.inviteToken(t, "first@example.test"), Login: "first", Name: "First", Password: "first test password"}))
	require.NoError(t, err)
	first := s.memberOf(t, child)

	_, err = werbotv1connect.NewMemberServiceClient(s.ClientAs(t, dbtest.Tenant{ID: child}, first), s.URL).InviteMember(t.Context(),
		connect.NewRequest(&werbotv1.InviteMemberRequest{Email: "second@example.test", Role: werbotv1.Role_ROLE_OWNER}))
	assertCode(t, connect.CodeFailedPrecondition, "plan limit reached: active_humans", err, "a second owner")
	assert.Equal(t, first, s.memberOf(t, child))
}

// memberOf is the only member of org.
func (s stand) memberOf(t *testing.T, org uuid.UUID) (user uuid.UUID) {
	t.Helper()
	require.Equal(t, 1, s.count(t, "membership WHERE org_id = $1", org))
	require.NoError(t, s.Pool.QueryRow(t.Context(), "SELECT user_id FROM membership WHERE org_id = $1", org).Scan(&user))
	return user
}
