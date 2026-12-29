package werbottest

import (
	"context"
	"runtime"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestWerbottestRLS: the server logs in as the non-superuser test login and
// serves its owner; Server.Pool runs as werbot_system; InOrg and System run
// as werbot_app in an organization and as werbot_system; InOrgReadOnly is
// InOrg in a read-only repeatable-read transaction.
func TestWerbottestRLS(t *testing.T) {
	s := Start(t, Options{})
	ctx := context.Background()
	_, err := werbotv1connect.NewAuthServiceClient(s.Client, s.URL).GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err, "positive control: the owner's session")

	var logins []string
	var super, bypass bool
	require.NoError(t, dbtest.LoginPool(t, s.Pool).QueryRow(ctx, `SELECT array_agg(DISTINCT a.usename::text), bool_or(r.rolsuper), bool_or(r.rolbypassrls)
		FROM pg_stat_activity a JOIN pg_roles r ON r.oid = a.usesysid
		WHERE a.datname = current_database()`).Scan(&logins, &super, &bypass))
	assert.Equal(t, []string{"werbot_test"}, logins, "the server and the test pools log in as werbot_test")
	assert.False(t, super)
	assert.False(t, bypass)

	var role string
	require.NoError(t, s.Pool.QueryRow(ctx, "SELECT current_user").Scan(&role))
	assert.Equal(t, "werbot_system", role, "Server.Pool")

	a := s.NewOrg(t, "a")
	var got [2]string
	require.NoError(t, InOrg(ctx, s.Pool, a.ID, a.Member, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT current_user, current_setting('werbot.org_id')").Scan(&got[0], &got[1])
	}))
	assert.Equal(t, [2]string{"werbot_app", a.ID.String()}, got)
	var ro [5]string
	require.NoError(t, InOrgReadOnly(ctx, s.Pool, a.ID, a.Member, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT current_user, current_setting('werbot.org_id'), current_setting('werbot.user_id'),
			current_setting('transaction_isolation'), current_setting('transaction_read_only')`).Scan(&ro[0], &ro[1], &ro[2], &ro[3], &ro[4])
	}))
	assert.Equal(t, [5]string{"werbot_app", a.ID.String(), a.Member.String(), "repeatable read", "on"}, ro, "InOrgReadOnly")
	require.NoError(t, System(ctx, s.Pool, func(tx pgx.Tx) error { return tx.QueryRow(ctx, "SELECT current_user").Scan(&role) }))
	assert.Equal(t, "werbot_system", role)
}

// TestNewOrgClients: ClientAs signs in as a user of a new organization, who
// sees only its resources; BearerAs is a CLI token of that user and, with a
// run, an agent token limited to the agent's procedures.
func TestNewOrgClients(t *testing.T) {
	s := Start(t, Options{})
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	ctx := context.Background()
	req := connect.NewRequest(&werbotv1.GetSessionRequest{})

	owner := s.ClientAs(t, a, a.Owner)
	me, err := werbotv1connect.NewAuthServiceClient(owner, s.URL).GetSession(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, a.ID.String(), me.Msg.GetOrganization().GetId())
	assert.Equal(t, a.Owner.String(), me.Msg.GetUser().GetId())
	res, err := werbotv1connect.NewResourceServiceClient(owner, s.URL).ListResources(ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	assert.Equal(t, []string{a.Resource.String()}, resourceIDs(res.Msg.GetResources()), "only a's resource, not b's")

	cli := s.BearerAs(t, b, b.Member, uuid.Nil)
	me, err = werbotv1connect.NewAuthServiceClient(cli, s.URL).GetSession(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, b.ID.String(), me.Msg.GetOrganization().GetId())
	assert.Equal(t, b.Member.String(), me.Msg.GetUser().GetId())

	agent := s.BearerAs(t, a, a.Member, a.AgentRun)
	run, err := werbotv1connect.NewAgentServiceClient(agent, s.URL).GetRun(ctx, connect.NewRequest(&werbotv1.GetRunRequest{Id: a.AgentRun.String()}))
	require.NoError(t, err, "an agent procedure")
	assert.Equal(t, a.AgentRun.String(), run.Msg.GetRun().GetId())
	_, err = werbotv1connect.NewAuthServiceClient(agent, s.URL).GetSession(ctx, req)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "not an agent procedure")

	assert.True(t, fails(t, func(tb testing.TB) { s.BearerAs(tb, a, a.Member, b.AgentRun) }), "a run of another organization makes no token")
}

// TestNewChildOrg: a child is an organization with its own people and the given parent.
func TestNewChildOrg(t *testing.T) {
	s := Start(t, Options{})
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	child, ofB := s.NewChildOrg(t, a.ID, "child"), s.NewChildOrg(t, b.ID, "of-b")
	me, err := werbotv1connect.NewAuthServiceClient(s.ClientAs(t, child, child.Owner), s.URL).
		GetSession(context.Background(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	assert.Equal(t, child.ID.String(), me.Msg.GetOrganization().GetId())
	for org, want := range map[uuid.UUID]*uuid.UUID{a.ID: nil, b.ID: nil, child.ID: &a.ID, ofB.ID: &b.ID} {
		var got *uuid.UUID
		require.NoError(t, s.Pool.QueryRow(context.Background(), "SELECT parent_id FROM organization WHERE id = $1", org).Scan(&got))
		assert.Equal(t, want, got)
	}
}

// TestWerbottestAsInstanceAdmin: AsInstanceAdmin is the context of the
// owner's browser session, with the flag Setup gave the owner.
func TestWerbottestAsInstanceAdmin(t *testing.T) {
	s := Start(t, Options{})
	s.ClientAs(t, Tenant{ID: s.OrgID}, s.OwnerID) // a second session of the owner
	p, err := principal.Require(s.AsInstanceAdmin(t))
	require.NoError(t, err)
	assert.NotEqual(t, uuid.Nil, p.SessionID)
	assert.Equal(t, principal.Principal{UserID: s.OwnerID, OrgID: s.OrgID, Role: principal.RoleOwner, SessionID: p.SessionID,
		AuthMethod: principal.AuthMethodCookie, InstanceAdmin: true}, p)

	_, err = s.Pool.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", s.OwnerID)
	require.NoError(t, err)
	assert.True(t, fails(t, func(tb testing.TB) { s.AsInstanceAdmin(tb) }), "an owner without the flag is no instance admin")
}

// failTB is t that records a failure of a helper instead of failing t.
type failTB struct {
	testing.TB
	failed bool
}

func (f *failTB) Helper()               {}
func (f *failTB) Errorf(string, ...any) { f.failed = true }
func (f *failTB) FailNow()              { f.failed = true; runtime.Goexit() }

// fails reports whether fn fails the test it gets.
func fails(t *testing.T, fn func(testing.TB)) bool {
	f := &failTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	<-done
	return f.failed
}

func resourceIDs(rs []*werbotv1.Resource) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.GetId())
	}
	return out
}
