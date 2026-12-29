package modules

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// as is ctx with the principal userID of orgID in role.
func as(ctx context.Context, orgID, userID uuid.UUID, role string) context.Context {
	return principal.With(ctx, principal.Principal{UserID: userID, OrgID: orgID, Role: role})
}

// sessionHook counts the sessions it is told about.
type sessionHook struct{ ended []uuid.UUID }

func (*sessionHook) Feature() sdk.Feature { return sdk.FeatureAIAssistant }

func (h *sessionHook) OnEnd(_ context.Context, _ pgx.Tx, s sdk.SessionInfo) error {
	h.ended = append(h.ended, s.ID)
	return nil
}

// Sessions reads sessions and their events as the session service does,
// in the organization asked for only.
func TestHostSessions(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	h := keepHost(t, Config{Pool: pool, History: session.New(pool)}, sdk.Module{Name: "t"})
	id := f.StartSession(t, pool, f.MemberID)
	_, err := sys.Exec(t.Context(), "UPDATE session SET kind = 'exec', command = 'uptime' WHERE id = $1", id)
	require.NoError(t, err)

	s, err := h.Sessions().Get(t.Context(), f.OrgID, id)
	require.NoError(t, err)
	assert.Equal(t, [4]any{id, f.MemberID, "uptime", "web"}, [4]any{s.ID, s.UserID, s.Command, s.ResourceName})
	events, total, err := h.Sessions().Events(t.Context(), f.OrgID, id, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, events, 1)
	assert.Equal(t, [2]string{"command", "uptime"}, [2]string{events[0].Kind, events[0].Text})

	other := dbtest.Org(t, pool)
	_, err = h.Sessions().Get(t.Context(), other, id)
	require.ErrorIs(t, err, sdk.ErrNotFound)
	_, _, err = h.Sessions().Events(t.Context(), other, id, 10)
	require.ErrorIs(t, err, sdk.ErrNotFound)
	_, _, err = h.Sessions().Events(t.Context(), f.OrgID, id, 0)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
}

// A session hook is called while its feature is enforced (an expired grant
// still enforces), never without a grant; it is added only in Init.
func TestHostSessionHookLicense(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	hist := session.New(pool)
	hook := &sessionHook{}
	var host sdk.Host
	g := grants{}
	newTestHost(t, Config{Pool: pool, History: hist}, g, sdk.Module{Name: "ai", Features: []sdk.Feature{sdk.FeatureAIAssistant},
		Init: func(_ context.Context, h sdk.Host) error { host = h; h.AddSessionHook(hook); return nil }})
	end := func() uuid.UUID {
		t.Helper()
		id := f.StartSession(t, pool, f.MemberID)
		require.NoError(t, hist.End(t.Context(), f.OrgID, f.InstanceID, id, "closed", nil, nil))
		return id
	}

	g[sdk.FeatureAIAssistant] = sdk.Grant{Enforce: true, Configure: false} // expired
	expired := end()
	assert.Equal(t, []uuid.UUID{expired}, hook.ended, "positive control: an expired grant still calls the hook")

	delete(g, sdk.FeatureAIAssistant)
	end()
	assert.Equal(t, []uuid.UUID{expired}, hook.ended, "no grant: the hook is not called")

	assert.PanicsWithValue(t, "sdk: AddSessionHook called outside Init", func() { host.AddSessionHook(hook) })
}

// auditAt inserts an audit event of orgID by actor (nil: system) at.
func auditAt(t *testing.T, sys *pgxpool.Pool, orgID uuid.UUID, actor *uuid.UUID, action string, at time.Time) uuid.UUID {
	t.Helper()
	kind := "system"
	if actor != nil {
		kind = "user"
	}
	_, err := sys.Exec(t.Context(), "SELECT werbot_month_partitions('audit_event', $1, $1)", at)
	require.NoError(t, err)
	var id uuid.UUID
	require.NoError(t, sys.QueryRow(t.Context(), `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type,
		target_id, data, created_at) VALUES ($1, $2, $3, $4, 'resource', 'r1', '{"secret": "kept out"}', $5) RETURNING id`,
		orgID, actor, kind, action, at).Scan(&id))
	return id
}

func recordIDs(rs []sdk.AuditRecord) (ids []uuid.UUID) {
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids
}

// SearchAudit runs with the asker's rights: owners and admins of the
// asker's organization only, never an agent token or a member.
func TestHostSearchAudit(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	g := dbtest.Seed(t, pool)
	h := keepHost(t, Config{Pool: pool, Audit: audit.New(audit.NewPostgres(pool))}, sdk.Module{Name: "t"})
	ctx := t.Context()
	t0 := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	start := auditAt(t, sys, f.OrgID, &f.AdminID, "session.start", t0)
	end := auditAt(t, sys, f.OrgID, nil, "session.end", t0.Add(time.Minute))
	login := auditAt(t, sys, f.OrgID, &f.MemberID, "user.login", t0.Add(2*time.Minute))
	foreign := auditAt(t, sys, g.OrgID, &g.AdminID, "session.start", t0)
	admin := as(ctx, f.OrgID, f.AdminID, principal.RoleAdmin)

	rs, err := h.SearchAudit(admin, sdk.AuditFilter{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{login, end, start}, recordIDs(rs), "own organization, newest first")
	assert.Equal(t, [4]string{"session.start", "user", "resource", "r1"}, [4]string{rs[2].Action, rs[2].ActorKind, rs[2].TargetType, rs[2].TargetID})
	require.NotNil(t, rs[2].ActorUserID)
	assert.Equal(t, f.AdminID, *rs[2].ActorUserID)
	assert.NotEmpty(t, rs[2].ActorLogin)

	rs, err = h.SearchAudit(admin, sdk.AuditFilter{Action: "session", Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{end, start}, recordIDs(rs), "a prefix matches session.*")
	rs, err = h.SearchAudit(admin, sdk.AuditFilter{From: t0, To: t0.Add(time.Minute), Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{start}, recordIDs(rs), "[From, To)")
	rs, err = h.SearchAudit(admin, sdk.AuditFilter{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{login}, recordIDs(rs))
	var memberLogin string
	require.NoError(t, sys.QueryRow(ctx, "SELECT login FROM users WHERE id = $1", f.MemberID).Scan(&memberLogin))
	rs, err = h.SearchAudit(admin, sdk.AuditFilter{Actor: strings.ToUpper(memberLogin), Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{login}, recordIDs(rs), "actor by login, any case")
	rs, err = h.SearchAudit(as(ctx, g.OrgID, g.OwnerID, principal.RoleOwner), sdk.AuditFilter{Limit: 50})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{foreign}, recordIDs(rs), "another organization's owner sees only its own")

	for _, limit := range []int{0, 51} {
		_, err = h.SearchAudit(admin, sdk.AuditFilter{Limit: limit})
		require.ErrorIs(t, err, sdk.ErrInvalidArgument, "limit %d", limit)
	}
	_, err = h.SearchAudit(as(ctx, f.OrgID, f.MemberID, principal.RoleMember), sdk.AuditFilter{Limit: 50})
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "member")
	agent := principal.With(ctx, principal.Principal{UserID: f.OwnerID, OrgID: f.OrgID, Role: principal.RoleOwner, AgentID: &f.AdminID})
	_, err = h.SearchAudit(agent, sdk.AuditFilter{Limit: 50})
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "agent token")
	_, err = h.SearchAudit(ctx, sdk.AuditFilter{Limit: 50})
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "no principal")
}

// writeForbid is a valid custom policy.
const writeForbid = `forbid (principal, action == Werbot::Action::"ssh.exec", resource) when { context.classes.contains("write") };`

func TestHostPolicyValidate(t *testing.T) {
	w := newPolicyWorld(t)
	pol := w.policy(t)
	require.NoError(t, pol.Validate(writeForbid))
	err := pol.Validate(`@id("x") forbid (principal, action, resource);`)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	assert.Contains(t, err.Error(), "@id")
}

// customRows counts the custom policies named name and their create events.
func customRows(t *testing.T, sys *pgxpool.Pool, name string) (policies, events int) {
	t.Helper()
	require.NoError(t, sys.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM custom_policy WHERE name = $1),
		(SELECT count(*) FROM audit_event WHERE action = 'custom_policy.create' AND data->>'name' = $1)`, name).Scan(&policies, &events))
	return policies, events
}

// CreateCustom creates in the module's transaction as an owner or admin
// with a fresh second factor, never as a member, an agent token or with a
// stale factor; the module's audit data never overrides the core keys.
func TestHostPolicyCreateCustom(t *testing.T) {
	w := newPolicyWorld(t)
	pool, f := w.pool, w.f
	sys := dbtest.SystemPool(t, pool)
	pol := w.policy(t)
	ctx := t.Context()
	dbtest.Fixture{}.TOTP(t, pool, newTestBox(t), f.AdminID)
	fresh := sessionCtx(t, pool, f.OrgID, f.AdminID, time.Minute)
	const cedar = writeForbid
	// create runs CreateCustom in a module tx; commit commits it whatever
	// CreateCustom answered, like a module that ignores the error.
	create := func(ctx context.Context, in sdk.CustomPolicyInput, commit bool) (id uuid.UUID, err error) {
		t.Helper()
		rollback := errors.New("rollback")
		txErr := dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			id, err = pol.CreateCustom(ctx, tx, in)
			if commit {
				return nil
			}
			return rollback
		})
		if commit {
			require.NoError(t, txErr, "the refusal leaves tx usable")
		} else {
			require.ErrorIs(t, txErr, rollback, "fn ran and rolled the tx back")
		}
		return id, err
	}

	id, err := create(fresh, sdk.CustomPolicyInput{Name: "ai-draft", Cedar: cedar, Enabled: true,
		AuditData: map[string]any{"draft_id": "d1", "name": "spoofed", "enabled": false}}, true)
	require.NoError(t, err)
	assert.NotEqual(t, uuid.Nil, id)
	var data map[string]any
	require.NoError(t, sys.QueryRow(ctx, `SELECT data FROM audit_event WHERE action = 'custom_policy.create'
		AND actor_user_id = $1`, f.AdminID).Scan(&data))
	assert.Equal(t, "d1", data["draft_id"], "module data joins the event")
	assert.Equal(t, [2]any{"ai-draft", true}, [2]any{data["name"], data["enabled"]}, "core keys win")

	_, err = create(fresh, sdk.CustomPolicyInput{Name: "rolled-back", Cedar: cedar}, false)
	require.NoError(t, err)
	p, e := customRows(t, sys, "rolled-back")
	assert.Equal(t, [2]int{0, 0}, [2]int{p, e}, "a rollback of the module tx leaves no row and no event")

	_, err = create(fresh, sdk.CustomPolicyInput{Name: "bad", Cedar: `@id("x") forbid (principal, action, resource);`}, true)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)

	_, err = create(fresh, sdk.CustomPolicyInput{Name: "no-room", Cedar: strings.Repeat(cedar+"\n", 100), Enabled: true}, true)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "no room for this text", "a module can show it")

	refused := map[string]context.Context{
		"member":     sessionCtx(t, pool, f.OrgID, f.MemberID, time.Minute),
		"agent":      principal.With(ctx, principal.Principal{UserID: f.AdminID, OrgID: f.OrgID, Role: principal.RoleAdmin, AgentID: &f.OwnerID}),
		"stale mfa":  sessionCtx(t, pool, f.OrgID, f.AdminID, 6*time.Minute),
		"no subject": ctx,
	}
	for name, c := range refused {
		_, err = create(c, sdk.CustomPolicyInput{Name: "refused", Cedar: cedar, Enabled: true}, true)
		require.Error(t, err, name)
		assert.Contains(t, []connect.Code{connect.CodePermissionDenied, connect.CodeUnauthenticated}, connect.CodeOf(err), name)
	}
	p, e = customRows(t, sys, "refused")
	assert.Equal(t, [2]int{0, 0}, [2]int{p, e}, "a refusal writes nothing, even when the module commits")
}
