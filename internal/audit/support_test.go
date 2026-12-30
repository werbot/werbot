package audit_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestSupportActorNamedAfterEnd: the log names the person of support by the name of
// the request, during the access, after it and without the account. An owner who
// decided about the request never gets that name, also when they have left.
func TestSupportActorNamedAfterEnd(t *testing.T) {
	e := newEnv(t)
	const name = "Support of acme"
	user, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.a.OrgID, Name: "acme"})
	dbtest.GrantSupport(t, e.pool, request)
	write := func(org uuid.UUID, actor *uuid.UUID, action string, request *uuid.UUID) {
		t.Helper()
		require.NoError(t, dbx.System(t.Context(), e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
			return auditlog.Write(t.Context(), tx, auditlog.Event{OrgID: &org, ActorUserID: actor, ActorKind: auditlog.ActorKind(actor),
				Action: action, SupportRequestID: request})
		}))
	}
	write(e.a.OrgID, &user, "support_access.request", &request)
	write(e.a.OrgID, &e.a.OtherMemberID, "support_access.approve", &request)
	write(e.a.OrgID, nil, "support_access.start", &request)
	write(e.a.OrgID, &user, "gateway.delete", nil)
	write(e.a.OrgID, &user, "support_access.test", nil)
	write(e.a.OrgID, &e.a.MemberID, "resource.update", nil)
	write(e.b.OrgID, &e.b.MemberID, "resource.update", nil)
	// The id of a request of A in the data of an event of B names nobody there.
	write(e.b.OrgID, &user, "resource.create", &request)

	owner, _ := e.identity(t, e.a.OtherMemberID)
	member, _ := e.identity(t, e.a.MemberID)
	memberB, _ := e.identity(t, e.b.MemberID)
	want := map[string]string{"support_access.request": name, "support_access.approve": owner, "support_access.start": "",
		"gateway.delete": name, "support_access.test": name, "resource.update": member}
	check := func(when string) {
		t.Helper()
		names := func(f dbtest.Fixture) map[string]string {
			evs, _, err := e.svc.ListEvents(t.Context(), f.Principal(f.OwnerID), audit.Filter{})
			require.NoError(t, err)
			got := map[string]string{}
			for _, ev := range evs {
				got[ev.Action] = ev.ActorLogin
			}
			return got
		}
		assert.Equal(t, want, names(e.a), when)
		assert.Equal(t, map[string]string{"resource.update": memberB, "resource.create": ""}, names(e.b), when)
	}
	check("during the access")
	dbtest.EndSupport(t, e.pool, request)
	check("after the access")
	_, err := e.sys.Exec(t.Context(), "DELETE FROM membership WHERE user_id = $1", e.a.OtherMemberID)
	require.NoError(t, err)
	want["support_access.approve"] = ""
	check("without the owner")
	_, err = e.sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", user)
	require.NoError(t, err)
	check("without the account")
}
