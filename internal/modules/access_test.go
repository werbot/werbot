package modules

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// accessWorld: the member holds one right of each kind and an agent
// profile; acc is Host.Access over the real services.
type accessWorld struct {
	pool                             *pgxpool.Pool
	sys                              *pgxpool.Pool // werbot_system: test SQL
	f                                dbtest.Fixture
	acc                              sdk.Access
	binding, grant, team, agent, cli uuid.UUID
}

func newAccessWorld(t *testing.T) accessWorld {
	t.Helper()
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	cfg := Config{Pool: pool, Access: access.New(pool, &dbtest.Mails{}, nil, access.Config{}),
		Identity: identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)}),
		Agents:   agentic.New(pool, &dbtest.Mails{}, agentic.Config{RevokeProfiles: oauth.RevokeAgentProfiles})}
	w := accessWorld{pool: pool, sys: dbtest.SystemPool(t, pool), f: f, acc: keepHost(t, cfg, sdk.Module{Name: "t"}).Access()}
	w.binding = insertRow(t, sys, `INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by)
		VALUES ($1, 'user', $2, $3, $2) RETURNING id`, f.OrgID, f.MemberID, f.ResourceID)
	w.grant = f.Grant(t, pool, f.MemberID, f.ResourceID, time.Hour)
	w.team = dbtest.Team(t, pool, f.OrgID, f.MemberID)
	w.agent = dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	w.cli = insertRow(t, sys, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at, agent_id)
		VALUES ($1, $2, 'werbot-cli', uuid_send(gen_random_uuid()), now() + interval '1 hour', now() + interval '1 day', $3) RETURNING id`,
		f.OrgID, f.MemberID, w.agent)
	return w
}

func insertRow(t *testing.T, sys *pgxpool.Pool, sql string, args ...any) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, sys.QueryRow(context.Background(), sql, args...).Scan(&id))
	return id
}

func (w accessWorld) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, w.sys.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

// revoke runs Host.Access.Revoke of the member's right in a module tx.
func (w accessWorld) revoke(t *testing.T, kind string, target uuid.UUID, actor *uuid.UUID, reason string) error {
	t.Helper()
	return dbx.InOrg(t.Context(), w.pool, w.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return w.acc.Revoke(t.Context(), tx, w.f.OrgID, kind, w.f.MemberID, target, actor, reason)
	})
}

// TestRevokeItem: each kind of right goes through Host.Access.Revoke,
// audited by its service with the reason by the actor (user) or the system;
// freezing the agent also revokes its profiles (agent_frozen); the
// snapshots are rebuilt after the commit; a repeat is sdk.ErrNotFound,
// except a frozen agent (nil).
func TestRevokeItem(t *testing.T) {
	w := newAccessWorld(t)
	f := w.f
	got := make(chan string, 16)
	ready, done := make(chan struct{}, 1), make(chan struct{})
	lctx, cancel := context.WithCancel(t.Context())
	go func() {
		defer close(done)
		_ = pgnotify.Listen(lctx, w.pool, map[string]func(string){pgnotify.OrgChanged: func(p string) { got <- p }},
			func() { ready <- struct{}{} }, func() {})
	}()
	t.Cleanup(func() { cancel(); <-done })
	<-ready

	items, err := w.acc.Items(t.Context(), f.OrgID, sdk.AccessScope{})
	require.NoError(t, err)
	require.Len(t, items, 4, "positive control: one right of each kind")
	reason := "access_review:" + uuid.NewString()
	for _, c := range []struct {
		kind   string
		target uuid.UUID
		actor  *uuid.UUID
		action string
	}{
		{sdk.ItemBinding, w.binding, &f.AdminID, "access.binding.delete"},
		{sdk.ItemGrant, w.grant, nil, "access.grant.revoke"},
		{sdk.ItemTeamMember, w.team, &f.AdminID, "team.member_remove"},
		{sdk.ItemAgentSponsorship, w.agent, nil, "agent.update"},
	} {
		require.NoError(t, w.revoke(t, c.kind, c.target, c.actor, reason), c.kind)
		kind := "system"
		if c.actor != nil {
			kind = "user"
		}
		assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM audit_event WHERE action = $1 AND target_id = $2
			AND actor_kind = $3 AND actor_user_id IS NOT DISTINCT FROM $4 AND data->>'reason' = $5`,
			c.action, c.target.String(), kind, c.actor, reason), c.kind)
		select {
		case p := <-got:
			assert.Equal(t, f.OrgID.String(), p, c.kind)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no werbot_org_changed after the commit", c.kind)
		}
	}

	items, err = w.acc.Items(t.Context(), f.OrgID, sdk.AccessScope{})
	require.NoError(t, err)
	assert.Empty(t, items, "every right is gone")
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM cli_session WHERE id = $1 AND revoke_reason = 'agent_frozen'`, w.cli))
	assert.Equal(t, 1, w.count(t, `SELECT count(*) FROM audit_event WHERE action = 'agent.profile.revoke'
		AND target_id = $1 AND actor_kind = 'system' AND actor_user_id IS NULL`, w.cli.String()))

	for kind, target := range map[string]uuid.UUID{sdk.ItemBinding: w.binding, sdk.ItemGrant: w.grant, sdk.ItemTeamMember: w.team} {
		assert.ErrorIs(t, w.revoke(t, kind, target, nil, reason), sdk.ErrNotFound, kind)
	}
	assert.NoError(t, w.revoke(t, sdk.ItemAgentSponsorship, w.agent, nil, reason), "a frozen agent")
	assert.Equal(t, 1, w.count(t, "SELECT count(*) FROM audit_event WHERE action = 'agent.update'"))
}

// TestRevokeItemInModuleTx: a revoke rolled back with the module tx leaves
// every right and writes no audit event.
func TestRevokeItemInModuleTx(t *testing.T) {
	w := newAccessWorld(t)
	f := w.f
	before := w.count(t, "SELECT count(*) FROM audit_event")
	rollback := errors.New("rollback")
	// A failed require inside fn still rolls the tx back (deferred in
	// dbx.InOrg), so the pool closes and the test fails fast.
	require.ErrorIs(t, dbx.InOrg(t.Context(), w.pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		for kind, target := range map[string]uuid.UUID{sdk.ItemBinding: w.binding, sdk.ItemGrant: w.grant,
			sdk.ItemTeamMember: w.team, sdk.ItemAgentSponsorship: w.agent} {
			require.NoError(t, w.acc.Revoke(t.Context(), tx, f.OrgID, kind, f.MemberID, target, &f.AdminID, "r"), kind)
		}
		return rollback
	}), rollback)

	items, err := w.acc.Items(t.Context(), f.OrgID, sdk.AccessScope{})
	require.NoError(t, err)
	assert.Len(t, items, 4, "every right is still there")
	assert.Equal(t, 1, w.count(t, "SELECT count(*) FROM cli_session WHERE id = $1 AND revoked_at IS NULL", w.cli))
	assert.Equal(t, before, w.count(t, "SELECT count(*) FROM audit_event"))
}

// TestHostAccess: Host.Access maps the refusals to sdk errors and keeps the
// module tx usable after them: an unknown kind or a bad reason is
// sdk.ErrInvalidArgument, a right of another organization or a missing one
// sdk.ErrNotFound; Items never lists another organization's rights.
func TestHostAccess(t *testing.T) {
	w := newAccessWorld(t)
	f := w.f
	b := dbtest.Seed(t, w.pool)
	foreign := b.Grant(t, w.pool, b.MemberID, b.ResourceID, time.Hour)

	require.NoError(t, dbx.InOrg(t.Context(), w.pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		ctx := t.Context()
		require.ErrorIs(t, w.acc.Revoke(ctx, tx, f.OrgID, "x", f.MemberID, w.grant, nil, "r"), sdk.ErrInvalidArgument)
		for _, reason := range []string{"", strings.Repeat("é", maxRevokeReason+1)} {
			require.ErrorIs(t, w.acc.Revoke(ctx, tx, f.OrgID, sdk.ItemGrant, f.MemberID, w.grant, nil, reason), sdk.ErrInvalidArgument)
		}
		require.ErrorIs(t, w.acc.Revoke(ctx, tx, f.OrgID, sdk.ItemGrant, b.MemberID, foreign, nil, "r"), sdk.ErrNotFound)
		require.ErrorIs(t, w.acc.Revoke(ctx, tx, f.OrgID, sdk.ItemBinding, f.MemberID, uuid.New(), nil, "r"), sdk.ErrNotFound)
		require.ErrorIs(t, w.acc.Revoke(ctx, tx, f.OrgID, sdk.ItemAgentSponsorship, f.OtherMemberID, w.agent, nil, "r"), sdk.ErrNotFound)
		return w.acc.Revoke(ctx, tx, f.OrgID, sdk.ItemGrant, f.MemberID, w.grant, nil, strings.Repeat("é", maxRevokeReason))
	}), "the refusals keep the tx usable")
	assert.Equal(t, 1, w.count(t, "SELECT count(*) FROM access_grant WHERE id = $1 AND revoked_at IS NULL", foreign))

	_, err := w.acc.Items(t.Context(), f.OrgID, sdk.AccessScope{Kinds: []string{"x"}})
	assert.ErrorIs(t, err, sdk.ErrInvalidArgument)
	items, err := w.acc.Items(t.Context(), b.OrgID, sdk.AccessScope{})
	require.NoError(t, err)
	require.Len(t, items, 1, "the other organization's grant only")
	assert.Equal(t, foreign, items[0].TargetID)
}
