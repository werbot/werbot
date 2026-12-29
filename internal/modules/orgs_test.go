package modules

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const organizationsSQL = "SELECT count(*) FROM organization"

// TestOrgsCreate: a child of the parent without members, an invitation to its owner and one
// event in each journal; that of the child has no address of the client.
func TestOrgsCreate(t *testing.T) {
	r := newOrgsRig(t)
	since := r.now(t)
	child, err := r.orgs.Create(r.admin(t), r.a.ID, "Acme", " O@acme.test ")
	require.NoError(t, err)

	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM organization WHERE id = $1 AND parent_id = $2 AND name = 'Acme'", child, r.a.ID))
	assert.Zero(t, r.count(t, "SELECT count(*) FROM membership WHERE org_id = $1", child))
	assert.Zero(t, r.count(t, "SELECT count(*) FROM usage_daily WHERE org_id = $1", child))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM org_setting WHERE org_id = $1", child))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM one_time_token WHERE org_id = $1 AND kind = 'invite' AND role = 'owner' AND email = 'o@acme.test'", child))
	assert.Equal(t, []string{"o@acme.test"}, r.mails.To("invite"))
	assert.Equal(t, "Acme", r.mails.Of("invite")[0].Data["org"])

	id := child.String()
	assert.Equal(t, []orgEvent{{"msp.child.create", id, clientAddress, r.a.Admin, map[string]any{"child_id": id, "name": "Acme", "owner_email": "o@acme.test"}}},
		r.events(t, r.a.ID, since))
	inChild := r.events(t, child, since)
	require.Len(t, inChild, 1)
	assert.Equal(t, [3]string{"member.invite", "", r.a.Admin.String()}, [3]string{inChild[0].Action, inChild[0].IP, inChild[0].Actor.String()})
	assert.Equal(t, []orgEvent{{"instance.org.create", id, clientAddress, r.a.Admin, map[string]any{"org_id": id, "name": "Acme", "parent_id": r.a.ID.String()}}},
		r.events(t, uuid.Nil, since))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM usage_daily WHERE org_id = $1 AND subject_id = $2", r.a.ID, r.a.Admin), "active at home")

	// a session that is bound to the identity provider of the parent may do it too
	bound := principal.Principal{UserID: r.a.Owner, OrgID: r.a.ID, Role: principal.RoleOwner, IdPBound: true}
	_, err = r.orgs.Create(principal.With(t.Context(), bound), r.a.ID, "Bound", "o@bound.test")
	require.NoError(t, err)
	r.untouched(t)
}

// calls are the methods of sdk.Orgs with a child of the parent; each letter goes to a new
// address, which has a limit of its own.
func (r *orgsRig) calls(ctx context.Context, parent, child uuid.UUID) map[string]func() error {
	return map[string]func() error{
		"Create":      func() error { _, err := r.orgs.Create(ctx, parent, "New", uuid.NewString()+"@acme.test"); return err },
		"Children":    func() error { _, err := r.orgs.Children(ctx, parent); return err },
		"InviteOwner": func() error { return r.orgs.InviteOwner(ctx, child, uuid.NewString()+"@acme.test") },
		"Enter":       func() error { _, _, err := r.orgs.Enter(ctx, child, entryReason, time.Hour); return err },
		"SetLimit":    func() error { return r.orgs.SetLimit(ctx, child, sdk.LimitActiveHumans, 1) },
	}
}

// TestOrgsRefuseCallers: only an owner or admin of the parent by an ordinary, enabled
// membership of now passes; nothing is counted or written for others.
func TestOrgsRefuseCallers(t *testing.T) {
	r := newOrgsRig(t)
	r.exec(t, "DELETE FROM membership WHERE org_id = $1", r.c.ID) // so that InviteOwner has something to do
	organizations := r.count(t, organizationsSQL)
	counted := r.count(t, "SELECT count(*) FROM rate_limit")
	ofA, ofC := dbtest.Rows(t, r.pool, r.a.ID), dbtest.Rows(t, r.pool, r.c.ID)
	unchanged := func(why string) {
		t.Helper()
		assert.Equal(t, organizations, r.count(t, organizationsSQL), why)
		assert.Equal(t, ofA, dbtest.Rows(t, r.pool, r.a.ID), why)
		assert.Equal(t, ofC, dbtest.Rows(t, r.pool, r.c.ID), why)
		assert.Empty(t, r.mails.Sent(), why)
		assert.Equal(t, counted, r.count(t, "SELECT count(*) FROM rate_limit"), "%s: nothing counts", why)
	}
	const notAdmin = "parent organization" // Enter says it in other words
	admin := principal.Principal{UserID: r.a.Admin, OrgID: r.a.ID, Role: principal.RoleAdmin}
	with := func(change func(p *principal.Principal)) context.Context {
		p := admin
		change(&p)
		return principal.With(t.Context(), p)
	}
	request := uuid.New()
	for why, tc := range map[string]struct {
		ctx  context.Context
		code connect.Code
		text string
	}{
		"nobody":       {t.Context(), connect.CodeUnauthenticated, ""},
		"a member":     {with(func(p *principal.Principal) { p.UserID, p.Role = r.a.Member, principal.RoleMember }), connect.CodePermissionDenied, notAdmin},
		"no admin yet": {with(func(p *principal.Principal) { p.Role = principal.RoleMember }), connect.CodePermissionDenied, notAdmin},
		"an agent":     {with(func(p *principal.Principal) { p.AgentID, p.RunID = &r.a.Agent, &r.a.AgentRun }), connect.CodePermissionDenied, "not allowed for agent tokens"},
		"support":      {with(func(p *principal.Principal) { p.SupportRequestID = &request }), connect.CodePermissionDenied, "not allowed during support access"},
		"an old role":  {with(func(p *principal.Principal) { p.UserID = r.a.Member }), connect.CodePermissionDenied, notAdmin},
		"no account":   {with(func(p *principal.Principal) { p.UserID = uuid.New() }), connect.CodePermissionDenied, notAdmin},
	} {
		for method, call := range r.calls(tc.ctx, r.a.ID, r.c.ID) {
			refusal(t, call(), tc.code, tc.text, why+": "+method)
		}
		unchanged(why)
	}

	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Admin)
	for method, call := range r.calls(r.admin(t), r.a.ID, r.c.ID) {
		refusal(t, call(), connect.CodePermissionDenied, notAdmin, "disabled: "+method)
	}
	unchanged("disabled")
	r.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Admin)

	_, supported := dbtest.NewSupport(t, r.pool, r.a)
	dbtest.GrantSupport(t, r.pool, supported)
	var helper uuid.UUID
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT requested_by FROM support_access_request WHERE id = $1", supported).Scan(&helper))
	ofA = dbtest.Rows(t, r.pool, r.a.ID)
	for method, call := range r.calls(with(func(p *principal.Principal) { p.UserID = helper }), r.a.ID, r.c.ID) {
		refusal(t, call(), connect.CodePermissionDenied, notAdmin, "a temporary membership: "+method)
	}
	unchanged("a temporary membership")
	r.factor(t, r.a.Admin)
	for method, call := range r.calls(r.admin(t), r.a.ID, r.c.ID) {
		require.NoError(t, call(), "control: "+method)
	}
	r.untouched(t)
}

// TestOrgsParent: the parent is the organization of the caller, active and no child itself.
func TestOrgsParent(t *testing.T) {
	r := newOrgsRig(t)
	organizations := r.count(t, organizationsSQL)
	_, err := r.orgs.Create(r.admin(t), r.b.ID, "New", "new@acme.test")
	refusal(t, err, connect.CodePermissionDenied, "not a parent organization admin", "B as the parent")
	_, err = r.orgs.Children(r.admin(t), r.b.ID)
	refusal(t, err, connect.CodePermissionDenied, "not a parent organization admin", "children of B")
	counted := r.count(t, "SELECT count(*) FROM rate_limit")
	_, err = r.orgs.Create(asUser(t, r.c, r.c.Admin, principal.RoleAdmin), r.c.ID, "New", "new@acme.test")
	refusal(t, err, connect.CodeFailedPrecondition, "child organization cannot have children", "a child")
	assert.Equal(t, counted, r.count(t, "SELECT count(*) FROM rate_limit"), "nothing counts")

	r.exec(t, "DELETE FROM membership WHERE org_id = $1", r.c.ID) // InviteOwner refuses one with members
	for state, text := range map[string]string{"suspended": "organization suspended", "pending_deletion": "organization pending deletion"} {
		r.exec(t, "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1", r.a.ID, state)
		for method, call := range r.calls(r.admin(t), r.a.ID, r.c.ID) {
			if method == "Enter" { // orglife.Gate alone refuses it
				continue
			}
			if method == "Children" {
				require.NoError(t, call(), "an inactive parent reads")
				continue
			}
			refusal(t, call(), connect.CodeFailedPrecondition, text, method)
		}
	}
	assert.Equal(t, organizations, r.count(t, organizationsSQL))
	assert.Empty(t, r.mails.Sent())
	r.untouched(t)
}

// TestOrgsCrossTenant: every id that is not a child of the parent gets one answer, and
// nothing is counted or written for it.
func TestOrgsCrossTenant(t *testing.T) {
	r := newOrgsRig(t)
	rate := func() int { return r.count(t, "SELECT count(*) FROM rate_limit") }
	counted := rate()
	ofA := dbtest.Rows(t, r.pool, r.a.ID)
	for why, id := range map[string]uuid.UUID{"the child of B": r.d.ID, "B": r.b.ID, "the parent itself": r.a.ID, "unknown": uuid.New(), "nil": uuid.Nil} {
		for _, method := range []string{"InviteOwner", "SetLimit", "Enter"} {
			err := r.calls(r.admin(t), r.a.ID, id)[method]()
			refusal(t, err, connect.CodeNotFound, "organization not found", why+": "+method)
			assert.EqualError(t, err, "not_found: organization not found: not found", why)
		}
	}
	assert.Equal(t, counted, rate(), "nothing counts")
	assert.Equal(t, ofA, dbtest.Rows(t, r.pool, r.a.ID))
	assert.Empty(t, r.mails.Sent())
	r.untouched(t)
}

func TestOrgsChildren(t *testing.T) {
	r := newOrgsRig(t)
	second := dbtest.NewChildTenant(t, r.pool, r.a.ID, "d2")
	r.exec(t, "UPDATE org_setting SET msp_access = 'standing' WHERE org_id = $1", second.ID)
	r.exec(t, "DELETE FROM membership WHERE org_id = $1 AND role = 'owner'", second.ID)
	require.NoError(t, r.orgs.SetLimit(r.admin(t), r.c.ID, sdk.LimitActiveHumans, 3))
	got, err := r.orgs.Children(r.admin(t), r.a.ID)
	require.NoError(t, err)
	require.Len(t, got, 2)
	for i := range got {
		assert.WithinDuration(t, time.Now(), got[i].CreatedAt, time.Minute)
		got[i].CreatedAt = time.Time{}
	}
	assert.Equal(t, []sdk.OrgInfo{
		{ID: r.c.ID, Name: r.c.Name, State: "active", Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 3}, Owned: true, MSPAccess: "approval"},
		{ID: second.ID, Name: second.Name, State: "active", MSPAccess: "standing"},
	}, got)
	r.untouched(t)
}

// TestOrgsInviteOwner: the invitation is repeated while nobody is a member; the link before
// it is gone.
func TestOrgsInviteOwner(t *testing.T) {
	r := newOrgsRig(t)
	child, err := r.orgs.Create(r.admin(t), r.a.ID, "Acme", "typo@acme.test")
	require.NoError(t, err)
	since := r.now(t)
	require.NoError(t, r.orgs.InviteOwner(r.admin(t), child, " Owner@acme.test"))
	assert.Equal(t, []string{"typo@acme.test", "owner@acme.test"}, r.mails.To("invite"))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM one_time_token WHERE org_id = $1 AND kind = 'invite'", child))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM one_time_token WHERE org_id = $1 AND email = 'owner@acme.test'", child))
	id := child.String()
	assert.Equal(t, []orgEvent{{"msp.child.invite", id, clientAddress, r.a.Admin, map[string]any{"child_id": id, "name": "Acme", "owner_email": "owner@acme.test"}}},
		r.events(t, r.a.ID, since))
	inChild := r.events(t, child, since)
	require.Len(t, inChild, 1)
	assert.Equal(t, [2]string{"member.invite", ""}, [2]string{inChild[0].Action, inChild[0].IP})

	counted := r.count(t, "SELECT count(*) FROM rate_limit")
	for range identity.LettersPerHour + 1 { // no letter goes out, so none counts for the address
		refusal(t, r.orgs.InviteOwner(r.admin(t), r.c.ID, "stranger@acme.test"), connect.CodeFailedPrecondition, "organization already has members", "members")
	}
	assert.Equal(t, counted, r.count(t, "SELECT count(*) FROM rate_limit"))
	require.NoError(t, r.orgs.InviteOwner(r.admin(t), child, "stranger@acme.test"), "the address has its letters")
	since = r.now(t)
	refusal(t, r.orgs.InviteOwner(r.admin(t), child, "no address"), connect.CodeInvalidArgument, "a valid email is required", "address")
	assert.Empty(t, r.events(t, r.a.ID, since))
	assert.Len(t, r.mails.Sent(), 3)
	r.untouched(t)
}

// TestOrgsCreateKeepsAdmin: the first child is the second organization of the installation.
// It is refused, and nobody is invited, while its only instance admin signs in through a
// provider without a verified domain; with the domain it is made.
func TestOrgsCreateKeepsAdmin(t *testing.T) {
	pool, _ := dbtest.New(t)
	r := &orgsRig{pool: pool, sys: dbtest.SystemPool(t, pool), mails: &dbtest.Mails{}, a: dbtest.NewTenant(t, pool, "a")}
	r.serve(t)
	r.exec(t, "UPDATE users SET instance_admin = true, password_hash = '' WHERE id = $1", r.a.Owner)
	before := dbtest.Rows(t, pool, r.a.ID)
	_, err := r.orgs.Create(r.admin(t), r.a.ID, "Acme", "o@acme.test")
	refusal(t, err, connect.CodeFailedPrecondition, "with a second organization no instance admin could manage the installation: "+
		"verify the email domain of your organization, or make somebody an instance admin who signs in with a password", "first child")
	assert.Equal(t, 1, r.count(t, organizationsSQL))
	assert.Equal(t, before, dbtest.Rows(t, pool, r.a.ID))
	assert.Empty(t, r.mails.Sent())
	assert.Zero(t, r.count(t, "SELECT count(*) FROM rate_limit"), "a refusal costs no letter")

	r.exec(t, "UPDATE users SET email = 'owner@' || $2 WHERE id = $1", r.a.Owner, r.a.DomainName)
	_, err = r.orgs.Create(r.admin(t), r.a.ID, "Acme", "o@acme.test")
	require.NoError(t, err)
}
