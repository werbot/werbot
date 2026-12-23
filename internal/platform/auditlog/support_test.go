package auditlog_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// supportEnv is an organization a with a person of support, and an organization b
// where another one has access at the same time.
type supportEnv struct {
	pool, sys     *pgxpool.Pool
	a, b          dbtest.Tenant
	user, request uuid.UUID
	userB, ofB    uuid.UUID
}

func newSupportEnv(t *testing.T) supportEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := supportEnv{pool: pool, sys: dbtest.SystemPool(t, pool), a: dbtest.NewTenant(t, pool, "a"), b: dbtest.NewTenant(t, pool, "b")}
	e.user, e.request = dbtest.NewSupport(t, pool, e.a)
	e.userB, e.ofB = dbtest.NewSupport(t, pool, e.b)
	dbtest.GrantSupport(t, pool, e.ofB)
	return e
}

// write writes ev in a and returns the data of the row.
func (e supportEnv) write(ctx context.Context, t *testing.T, ev auditlog.Event) (data map[string]any) {
	t.Helper()
	ev.Action = "x.y"
	require.NoError(t, dbx.System(ctx, e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
		if err := auditlog.Write(ctx, tx, ev); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT data FROM audit_event WHERE xid = pg_current_xact_id() AND action = 'x.y'").Scan(&data)
	}))
	return data
}

// inOrg is write as the server does it for a gateway: as werbot_app in a, without a user.
func (e supportEnv) inOrg(t *testing.T, ev auditlog.Event) (data map[string]any) {
	t.Helper()
	ev.Action = "x.y"
	require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		if err := auditlog.Write(t.Context(), tx, ev); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), "SELECT data FROM audit_event WHERE xid = pg_current_xact_id() AND action = 'x.y'").Scan(&data)
	}))
	return data
}

// session is a session of user in org that request started, nil for a regular member.
func (e supportEnv) session(t *testing.T, org, user uuid.UUID, request *uuid.UUID) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `INSERT INTO session (org_id, user_id, client_ip, support_request_id)
		VALUES ($1, $2, '10.0.0.1', $3) RETURNING id`, org, user, request).Scan(&id))
	return id
}

// TestWriteAddsSupportRequestID: an event has the request of the access that caused
// it, whoever writes it, during the access and after it, and no other event has one.
func TestWriteAddsSupportRequestID(t *testing.T) {
	e := newSupportEnv(t)
	other := uuid.New()
	regular := e.session(t, e.a.ID, e.a.Member, nil)
	dbtest.GrantSupport(t, e.pool, e.request)
	own := e.session(t, e.a.ID, e.user, &e.request)
	beforeAccess := e.session(t, e.a.ID, e.user, nil)
	inB := e.session(t, e.b.ID, e.userB, &e.ofB)
	as := func(user, org uuid.UUID, request *uuid.UUID) context.Context {
		return principal.With(t.Context(), principal.Principal{UserID: user, OrgID: org, SupportRequestID: request})
	}
	type event = auditlog.Event
	ended := false
	check := func(name string, want *uuid.UUID, ctx context.Context, ev event) {
		t.Run(name, func(t *testing.T) {
			if ctx == nil {
				ctx = t.Context()
			}
			writes := map[string]func() map[string]any{"system": func() map[string]any { return e.write(ctx, t, ev) }}
			if _, ok := principal.From(ctx); !ok && ev.OrgID != nil {
				writes["app"] = func() map[string]any { return e.inOrg(t, ev) }
			}
			for role, write := range writes {
				data := write()
				if want == nil {
					assert.NotContains(t, data, "support_request_id", role)
				} else {
					assert.Equal(t, want.String(), data["support_request_id"], role)
				}
				assert.Len(t, data, len(ev.Data)+map[bool]int{true: 1}[want != nil], role)
			}
		})
	}
	data := map[string]any{"name": "db", "none": nil}
	for range 2 {
		check("person", &e.request, nil, event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user", Data: data})
		check("gateway names the person", &e.request, nil, event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "gateway"})
		check("session of the target", &e.request, nil, event{OrgID: &e.a.ID, ActorKind: "gateway", TargetType: "session", TargetID: own.String()})
		check("session of the data, a string", &e.request, nil, event{OrgID: &e.a.ID, ActorKind: "system", Data: map[string]any{"session_id": own.String()}})
		check("session of the data, an id", &e.request, nil, event{OrgID: &e.a.ID, ActorKind: "system", Data: map[string]any{"session_id": own}})
		check("principal", &e.request, as(e.user, e.a.ID, &e.request), event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user", Data: data})
		check("principal, an act of the system", &e.request, as(e.user, e.a.ID, &e.request), event{OrgID: &e.a.ID, ActorKind: "system"})
		check("the event names the request", &e.request, nil, event{OrgID: &e.a.ID, ActorUserID: &e.a.Owner, ActorKind: "user", SupportRequestID: &e.request})
		check("installation, the event names the request", &e.request, nil, event{ActorUserID: &e.user, ActorKind: "user", SupportRequestID: &e.request})

		check("regular member", nil, nil, event{OrgID: &e.a.ID, ActorUserID: &e.a.Member, ActorKind: "user", Data: data})
		check("owner acts on the session of support", nil, nil, event{OrgID: &e.a.ID, ActorUserID: &e.a.Owner, ActorKind: "user", TargetType: "session", TargetID: own.String()})
		check("system", nil, nil, event{OrgID: &e.a.ID, ActorKind: "system"})
		check("installation", nil, as(e.user, e.a.ID, &e.request), event{ActorUserID: &e.user, ActorKind: "user"})
		check("session of a member", nil, nil, event{OrgID: &e.a.ID, ActorKind: "gateway", TargetType: "session", TargetID: regular.String()})
		check("session from before the access", nil, nil, event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "gateway", TargetType: "session", TargetID: beforeAccess.String()})
		check("session of B", nil, nil, event{OrgID: &e.a.ID, ActorKind: "gateway", TargetType: "session", TargetID: inB.String()})
		check("no session", nil, nil, event{OrgID: &e.a.ID, ActorKind: "gateway", TargetType: "session", TargetID: "x"})
		check("person of support of B", nil, nil, event{OrgID: &e.a.ID, ActorUserID: &e.userB, ActorKind: "gateway"})
		check("principal of B", nil, as(e.userB, e.b.ID, &e.ofB), event{OrgID: &e.a.ID, ActorKind: "system"})
		check("stranger", nil, nil, event{OrgID: &e.a.ID, ActorUserID: &other, ActorKind: "user"})
		if !ended {
			ended = true
			dbtest.EndSupport(t, e.pool, e.request)
		}
	}

	// A later regular membership ends it: the access of another time does not count.
	_, err := e.sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.a.ID, e.user)
	require.NoError(t, err)
	check("member of support later", nil, nil, event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user"})
	check("their session of then", &e.request, nil, event{OrgID: &e.a.ID, ActorKind: "gateway", TargetType: "session", TargetID: own.String()})
}

// TestSupportPendingRequestMarksNothing: a request that never gave an access leaves
// no mark on the events of its requester.
func TestSupportPendingRequestMarksNothing(t *testing.T) {
	e := newSupportEnv(t)
	assert.Empty(t, e.write(t.Context(), t, auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user"}))
}

// TestDataCannotMark: nobody marks an event, nor hides a mark, through its data.
func TestDataCannotMark(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	for name, v := range map[string]any{"another request": e.ofB, "null": nil, "text": "x"} {
		for _, actor := range []uuid.UUID{e.user, e.a.Member} {
			ev := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &actor, ActorKind: "user", Action: "x.y", Data: map[string]any{"support_request_id": v}}
			err := dbx.InOrg(t.Context(), e.pool, e.a.ID, actor, func(tx pgx.Tx) error { return auditlog.Write(t.Context(), tx, ev) })
			require.ErrorContains(t, err, "support_request_id is not allowed", name)
			_, _, err = auditlog.InsertFrom(ev, "s", "id", "k", 1)
			require.ErrorContains(t, err, "support_request_id is not allowed", name)
		}
	}
	assert.Zero(t, count(t, e.sys, "SELECT count(*) FROM audit_event WHERE action = 'x.y'"))
	assert.Equal(t, e.request.String(), e.write(t.Context(), t, auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user"})["support_request_id"], "control")
}

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

// TestSupportEventsNotCounted: no event of support is usage of the organization, by
// whichever way it gets its mark; the same event of a member is.
func TestSupportEventsNotCounted(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	agent := uuid.New()
	inB := active(t, e.sys, e.b.ID)
	for _, ev := range []auditlog.Event{
		{ActorUserID: &e.user, ActorKind: "user"},
		{ActorUserID: &e.user, ActorKind: "user", ActorAgentID: &agent},
		{ActorUserID: &e.a.Admin, ActorKind: "user", SupportRequestID: &e.request},
		{ActorKind: "system"},
	} {
		ev.OrgID = &e.a.ID
		e.write(t.Context(), t, ev)
	}
	ctx := principal.With(t.Context(), principal.Principal{UserID: e.user, OrgID: e.a.ID, SupportRequestID: &e.request})
	e.write(ctx, t, auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user"})
	assert.Empty(t, active(t, e.sys, e.a.ID))

	e.write(t.Context(), t, auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.a.Admin, ActorKind: "user"})
	assert.Equal(t, map[uuid.UUID]string{e.a.Admin: "human"}, active(t, e.sys, e.a.ID))
	assert.Equal(t, inB, active(t, e.sys, e.b.ID))
}

// TestInsertFromMarksSupport: InsertFrom marks as Write does and says so.
func TestInsertFromMarksSupport(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	for actor, want := range map[uuid.UUID]*string{e.user: new(e.request.String()), e.a.Member: nil} {
		require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.ID, actor, func(tx pgx.Tx) error {
			sql, args, err := auditlog.InsertFrom(auditlog.Event{OrgID: &e.a.ID, ActorUserID: &actor, ActorKind: "user", Action: "x.from"}, "src", "id", "row_id", 2)
			require.NoError(t, err)
			var support bool
			require.NoError(t, tx.QueryRow(t.Context(), "WITH src AS (SELECT $1::text AS id) "+sql, append([]any{"a"}, args...)...).Scan(&support))
			assert.Equal(t, want != nil, support)
			var got *string
			require.NoError(t, tx.QueryRow(t.Context(), "SELECT data->>'support_request_id' FROM audit_event WHERE actor_user_id = $1 AND action = 'x.from' AND data->>'row_id' = 'a'", actor).Scan(&got))
			assert.Equal(t, want, got)
			return nil
		}))
	}
}
