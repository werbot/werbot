package access_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/principal"
)

// limited are the events of refused break-glass requests of all organizations.
func (e askEnv) limited(t *testing.T) []string {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT concat_ws(' ', org_id, actor_user_id, actor_kind, target_type, target_id, data) FROM audit_event
		WHERE action = 'access.request.limit'`)
	require.NoError(t, err)
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return lines
}

// limitLine is the event of limited about the member.
func (e askEnv) limitLine() string {
	return fmt.Sprintf(`%[1]s %[2]s user user %[2]s {"break_glass": true}`, e.f.OrgID, e.f.MemberID)
}

// hangUp is a tracer that calls itself after each commit.
type hangUp func()

func (hangUp) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (h hangUp) TraceQueryEnd(_ context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if d.CommandTag.String() == "COMMIT" {
		h()
	}
}

// TestBreakGlassLimitHangUp: the caller of the first refused break-glass request hangs up as
// soon as it is counted. The minute still has its one event.
func TestBreakGlassLimitHangUp(t *testing.T) {
	e := newAskEnv(t)
	person := e.f.Principal(e.f.MemberID)
	_, err := e.ask(person, true)
	require.NoError(t, err)
	addCount(t, e.pool, access.BreakGlassPerMinute-1)

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	cfg := e.app.Config()
	cfg.ConnConfig.Tracer = hangUp(cancel)
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	defer pool.Close()
	_, err = e.newService(pool).CreateRequest(ctx, person, access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x", BreakGlass: true})
	require.Error(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the caller hung up")

	_, err = e.ask(person, true)
	require.ErrorContains(t, err, tooManyAsks)
	assert.Equal(t, []string{e.limitLine()}, e.limited(t))
}

// TestBreakGlassLimitOfAgents: all agents of a person share one count beside the one of the
// person. Neither takes anything from the other nor gives it more, whoever is first.
func TestBreakGlassLimitOfAgents(t *testing.T) {
	for name, agentsFirst := range map[string]bool{"agents first": true, "person first": false} {
		t.Run(name, func(t *testing.T) {
			e := newAskEnv(t)
			person := []principal.Principal{e.f.Principal(e.f.MemberID)}
			agents := []principal.Principal{e.run(t, e.f.MemberID), runPrincipal(t, e.pool, e.f, e.f.MemberID, "second")}
			order := [][]principal.Principal{person, agents}
			if agentsFirst {
				order = [][]principal.Principal{agents, person}
			}
			for _, who := range order {
				for i := range access.BreakGlassPerMinute {
					_, err := e.ask(who[i%len(who)], true)
					require.NoError(t, err, "request %d", i+1)
				}
				for _, p := range who {
					_, err := e.ask(p, true)
					require.ErrorContains(t, err, tooManyAsks)
				}
			}
			assert.Equal(t, []string{e.limitLine(), e.limitLine()}, e.limited(t), "one for each count")
			assert.Len(t, e.q.To("break_glass"), 2*2*access.BreakGlassPerMinute, "the owner and the admin, for each request")

			_, err := e.ask(e.run(t, e.f.OtherMemberID), true)
			require.NoError(t, err, "an agent of another person")
		})
	}
}
