package auditlog_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestWriteSessionsMatchesWrite: the rows are those of Write for each of the sessions,
// with the mark of support access for those that it started. A session of B named for A
// gets no mark, and an event during a request of support has that of the principal.
func TestWriteSessionsMatchesWrite(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	sessions := []uuid.UUID{e.session(t, e.a.ID, e.a.Member, nil), e.session(t, e.a.ID, e.user, &e.request), e.session(t, e.b.ID, e.userB, &e.ofB)}
	support := principal.With(t.Context(), principal.Principal{UserID: e.user, OrgID: e.a.ID, SupportRequestID: &e.request})
	for name, c := range map[string]struct {
		actor     string
		asSupport bool
		marked    int
	}{"by the system": {"system", false, 1}, "by a gateway": {"gateway", false, 1}, "in a request of support": {"system", true, 3}} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if c.asSupport {
				ctx = support
			}
			ev := auditlog.Event{OrgID: &e.a.ID, ActorKind: c.actor, Action: "x.one", TargetType: "session", IP: netip.MustParseAddr("203.0.113.7"), Data: map[string]any{"reason": "r"}}
			require.NoError(t, dbx.System(ctx, e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
				for _, id := range sessions {
					ev.TargetID = id.String()
					if err := auditlog.Write(ctx, tx, ev); err != nil {
						return err
					}
				}
				ev.Action = "x.many"
				if err := auditlog.WriteSessions(ctx, tx, ev, sessions); err != nil {
					return err
				}
				const rows = `SELECT array_agg(to_jsonb(e) - 'id' - 'action' ORDER BY id) FROM audit_event e WHERE xid = pg_current_xact_id() AND action = $1`
				var one, many []map[string]any
				if err := tx.QueryRow(ctx, rows, "x.one").Scan(&one); err != nil {
					return err
				}
				if err := tx.QueryRow(ctx, rows, "x.many").Scan(&many); err != nil {
					return err
				}
				require.Len(t, one, len(sessions))
				assert.Equal(t, one, many)
				marked := 0
				for _, row := range many {
					if row["data"].(map[string]any)[auditlog.SupportKey] == e.request.String() {
						marked++
					}
				}
				assert.Equal(t, c.marked, marked)
				return nil
			}))
		})
	}
}

// TestWriteUsersMatchesWrite: the rows are those of Write for each of the users, also of
// somebody with support access, and an event during a request of support has its mark.
func TestWriteUsersMatchesWrite(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	users := []uuid.UUID{e.a.Member, e.user, e.userB}
	support := principal.With(t.Context(), principal.Principal{UserID: e.user, OrgID: e.a.ID, SupportRequestID: &e.request})
	for marked, ctx := range map[int]context.Context{0: t.Context(), 3: support} {
		ev := auditlog.Event{OrgID: &e.a.ID, ActorKind: "system", Action: "x.one", TargetType: "user", Data: map[string]any{"from": "member"}}
		require.NoError(t, dbx.System(ctx, e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
			for _, id := range users {
				ev.TargetID = id.String()
				if err := auditlog.Write(ctx, tx, ev); err != nil {
					return err
				}
			}
			ev.Action = "x.many"
			if err := auditlog.WriteUsers(ctx, tx, ev, users); err != nil {
				return err
			}
			var one, many []map[string]any
			const rows = `SELECT array_agg(to_jsonb(e) - 'id' - 'action' ORDER BY id) FROM audit_event e WHERE xid = pg_current_xact_id() AND action = $1`
			require.NoError(t, tx.QueryRow(ctx, rows, "x.one").Scan(&one))
			require.NoError(t, tx.QueryRow(ctx, rows, "x.many").Scan(&many))
			require.Len(t, one, len(users))
			assert.Equal(t, one, many)
			n := 0
			for _, row := range many {
				if row["data"].(map[string]any)[auditlog.SupportKey] == e.request.String() {
					n++
				}
			}
			assert.Equal(t, marked, n)
			return nil
		}))
	}
}

// TestWriteSessionsRejects: it is for events of no person in an organization only: it
// neither counts who is active nor looks an actor up.
func TestWriteSessionsRejects(t *testing.T) {
	org, user := uuid.New(), uuid.New()
	for name, e := range map[string]auditlog.Event{
		"no organization": {ActorKind: "system", Action: "x.y"},
		"a person":        {OrgID: &org, ActorKind: "user", ActorUserID: &user, Action: "x.y"},
		"a tool":          {OrgID: &org, ActorKind: "agent", Action: "x.y"},
		"an actor":        {OrgID: &org, ActorKind: "system", ActorUserID: &user, Action: "x.y"},
		"no action":       {OrgID: &org, ActorKind: "system"},
	} {
		assert.Error(t, auditlog.WriteSessions(t.Context(), nil, e, []uuid.UUID{uuid.New()}), name)
	}
}
