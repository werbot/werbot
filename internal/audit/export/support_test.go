package export

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestReadNamesSupport: both streams of an export name the person of support by the
// name of the request with the id of the request beside it, and never have the
// address, whenever the event is read: during the access, after it and without the
// account. A member keeps login and address and has no request.
func TestReadNamesSupport(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	tn, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	user, request := dbtest.NewSupport(t, pool, tn)
	dbtest.GrantSupport(t, pool, request)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	exec("DELETE FROM audit_event")
	for _, actor := range []uuid.UUID{user, tn.Member} {
		commitEvent(t, sys, &tn.ID, auditlog.Event{Action: "x.y", ActorUserID: &actor, ActorKind: "user"})
	}
	commitEvent(t, sys, &b.ID, auditlog.Event{Action: "x.y", ActorUserID: &b.Member, ActorKind: "user"})
	for actor, request := range map[uuid.UUID]*uuid.UUID{user: &request, tn.Member: nil} {
		exec(`WITH s AS (INSERT INTO session (org_id, user_id, client_ip, support_request_id) VALUES ($1, $2, '10.0.0.1', $3) RETURNING id)
			INSERT INTO query_event (org_id, session_id, t, kind, text) SELECT $1, id, now(), 'query', 'SELECT 1' FROM s`, tn.ID, actor, request)
	}
	var login, email string
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT login, email FROM users WHERE id = $1", tn.Member).Scan(&login, &email))
	check := func(when string) {
		t.Helper()
		for _, s := range []Stream{StreamAudit, StreamQueries} {
			got, marks := map[string]string{}, map[string]any{}
			events := readWant(t, pool, tn.ID, s, 2).Events
			for _, n := range events {
				got[n.Actor.Login] = n.Actor.Email
				marks[n.Actor.Login] = n.Data["support_request_id"]
			}
			assert.Equal(t, map[string]string{"Support of " + tn.Name: "", login: email}, got, "%s, %s", s, when)
			assert.Equal(t, map[string]any{"Support of " + tn.Name: request.String(), login: nil}, marks, "%s, %s", s, when)
			raw, err := json.Marshal(events)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "@support.example.test", "%s, %s", s, when)
		}
		require.Len(t, readWant(t, pool, b.ID, StreamAudit, 1).Events, 1)
	}
	check("during the access")
	dbtest.EndSupport(t, pool, request)
	check("after the access")
	exec("DELETE FROM users WHERE id = $1", user)
	check("without the account")
}
