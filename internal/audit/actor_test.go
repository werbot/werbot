package audit_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
)

// identity returns the login and the email of user id.
func (e env) identity(t *testing.T, id uuid.UUID) (login, email string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT login, email FROM users WHERE id = $1", id).Scan(&login, &email))
	return login, email
}

func TestAuditFilterActor(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	e.write(t, e.a, &e.a.AdminID, "resource.update", "", "", now)
	e.write(t, e.a, &e.a.OwnerID, "member.invite", "", "", now)
	e.write(t, e.a, nil, "gateway.join", "", "", now)
	p := e.a.Principal(e.a.AdminID)
	login, email := e.identity(t, e.a.AdminID)

	list := func(f audit.Filter) []string {
		t.Helper()
		evs, _, err := e.svc.ListEvents(t.Context(), p, f)
		require.NoError(t, err)
		return actions(evs)
	}
	assert.Len(t, list(audit.Filter{}), 3, "no actor lists every event")
	assert.Equal(t, []string{"resource.update"}, list(audit.Filter{Actor: strings.ToUpper(login)}), "login, any case")
	assert.Equal(t, []string{"resource.update"}, list(audit.Filter{Actor: strings.ToUpper(email)}), "email, any case")
	assert.Empty(t, list(audit.Filter{Actor: "nobody"}), "an unknown actor matches nothing")
}

func TestAuditFilterActorForeignMember(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	// A user of org b is the actor of one event in org a and one in org b.
	e.write(t, e.a, &e.b.AdminID, "resource.update", "", "", now)
	e.write(t, e.b, &e.b.AdminID, "member.invite", "", "", now)
	e.write(t, e.b, &e.b.OwnerID, "member.remove", "", "", now)
	login, email := e.identity(t, e.b.AdminID)
	pa, pb := e.a.Principal(e.a.AdminID), e.b.Principal(e.b.AdminID)

	evs, _, err := e.svc.ListEvents(t.Context(), pb, audit.Filter{Actor: login})
	require.NoError(t, err)
	assert.Equal(t, []string{"member.invite"}, actions(evs), "the member's own organization finds the event")
	evs, _, err = e.svc.ListEvents(t.Context(), pa, audit.Filter{ActorUserID: &e.b.AdminID})
	require.NoError(t, err)
	require.Equal(t, []string{"resource.update"}, actions(evs), "org a holds an event of that user")

	for _, actor := range []string{login, email} {
		evs, _, err = e.svc.ListEvents(t.Context(), pa, audit.Filter{Actor: actor})
		require.NoError(t, err)
		assert.Empty(t, evs, "a user outside the organization never matches %q", actor)
	}
}
