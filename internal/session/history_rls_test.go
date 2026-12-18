package session_test

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
)

// TestDecisionHistoryUnderRLS: the decision history of each of two
// organizations holds its own allowed session, policy denial and query
// event, and no record of the other organization.
func TestDecisionHistoryUnderRLS(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	_, err := sys.Exec(t.Context(), `SELECT werbot_month_partitions('audit_event', now() - interval '1 day', now()),
		werbot_month_partitions('query_event', now() - interval '1 day', now())`)
	require.NoError(t, err)
	svc := session.New(pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	for _, tn := range []dbtest.Tenant{a, b} {
		_, err := sys.Exec(t.Context(), "UPDATE resource SET type = 'mysql' WHERE id = $1", tn.Resource)
		require.NoError(t, err)
		_, err = sys.Exec(t.Context(), `INSERT INTO query_event (org_id, session_id, t, kind, text, db, classes, decision)
			VALUES ($1, $2, now(), 'query', 'SELECT 1', 'app', '{read}', 'allow')`, tn.ID, tn.Session)
		require.NoError(t, err)
		member := tn.Member
		require.NoError(t, svc.Deny(t.Context(), tn.ID, []session.Denial{{UserID: &member, Resource: tn.Name, Reason: "denied"}}))
	}

	for _, c := range []struct{ own, other dbtest.Tenant }{{a, b}, {b, a}} {
		recs, truncated, err := svc.DecisionHistory(t.Context(), c.own.ID, time.Now().Add(-time.Hour), time.Now().Add(time.Minute), 10)
		require.NoError(t, err)
		assert.False(t, truncated)
		sources := map[string]int{}
		for _, r := range recs {
			sources[r.Source]++
			assert.Equal(t, [2]any{c.own.Member, c.own.Resource}, [2]any{r.UserID, r.ResourceID},
				"%s has a %s record of %s", c.own.Name, r.Source, c.other.Name)
		}
		assert.Equal(t, map[string]int{session.SourceSessionStart: 1, session.SourceSessionDeny: 1, session.SourceQuery: 1}, sources,
			"positive control: %s sees its own records", c.own.Name)
	}
}

// TestDecisionHistoryKeepsRemovedMember: a policy denial of a member
// removed from the organization afterwards stays in its decision history.
func TestDecisionHistoryKeepsRemovedMember(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	_, err := sys.Exec(t.Context(), "SELECT werbot_month_partitions('audit_event', now() - interval '1 day', now())")
	require.NoError(t, err)
	svc := session.New(pool)
	tn := dbtest.NewTenant(t, pool, "a")
	admin := tn.Admin
	require.NoError(t, svc.Deny(t.Context(), tn.ID, []session.Denial{{UserID: &admin, Resource: tn.Name, Reason: "denied"}}))
	history := func() []session.Recorded {
		recs, _, err := svc.DecisionHistory(t.Context(), tn.ID, time.Now().Add(-time.Hour), time.Now().Add(time.Minute), 10)
		require.NoError(t, err)
		return slices.DeleteFunc(recs, func(r session.Recorded) bool { return r.Source != session.SourceSessionDeny })
	}
	require.Len(t, history(), 1, "positive control: the member's denial")

	_, err = sys.Exec(t.Context(), "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", tn.ID, admin)
	require.NoError(t, err)
	recs := history()
	require.Len(t, recs, 1, "the denial of the removed member stays")
	assert.Equal(t, [2]any{admin, tn.Resource}, [2]any{recs[0].UserID, recs[0].ResourceID})
}
