package audit_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestListInstanceEvents: an instance admin reads the events without an
// organization, and only them, whatever the role; nobody else does, and the
// journal of an organization never shows them.
func TestListInstanceEvents(t *testing.T) {
	e := newEnv(t)
	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	_, err := e.sys.Exec(t.Context(), "SELECT werbot_month_partitions('audit_event', $1, $1)", t0)
	require.NoError(t, err)
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Minute) }
	for i, ev := range []struct {
		action, target string
		actor          *uuid.UUID
	}{{"instance.org.create", "o1", &e.a.OwnerID}, {"instance.user.delete", "u1", &e.b.OwnerID}, {"license.set", "", &e.a.OwnerID}, {"instances.x", "", nil}} {
		_, err := e.sys.Exec(t.Context(), `INSERT INTO audit_event (actor_user_id, actor_kind, action, target_type, target_id, data, created_at)
			VALUES ($1, 'user', $2, 'thing', $3, '{"k": "v"}', $4)`, ev.actor, ev.action, ev.target, at(i))
		require.NoError(t, err)
	}
	e.write(t, e.a, &e.a.OwnerID, "instance.of_org", "thing", "o1", at(0))
	var login, email string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT login, email FROM users WHERE id = $1", e.b.OwnerID).Scan(&login, &email))
	p := e.a.Principal(e.a.MemberID)
	p.InstanceAdmin = true

	from, to := at(1), at(3)
	for name, tc := range map[string]struct {
		f    audit.Filter
		next int
		want []string
	}{
		"all":    {audit.Filter{}, 0, []string{"instances.x", "license.set", "instance.user.delete", "instance.org.create"}},
		"group":  {audit.Filter{Action: "instance"}, 0, []string{"instance.user.delete", "instance.org.create"}},
		"exact":  {audit.Filter{Action: "license.set"}, 0, []string{"license.set"}},
		"range":  {audit.Filter{From: &from, To: &to}, 0, []string{"license.set", "instance.user.delete"}},
		"actor":  {audit.Filter{ActorUserID: &e.a.OwnerID}, 0, []string{"license.set", "instance.org.create"}},
		"login":  {audit.Filter{Actor: login}, 0, []string{"instance.user.delete"}},
		"email":  {audit.Filter{Actor: strings.ToUpper(email)}, 0, []string{"instance.user.delete"}},
		"target": {audit.Filter{TargetType: "thing", TargetID: "o1"}, 0, []string{"instance.org.create"}},
		"page 1": {audit.Filter{PageSize: 3}, 2, []string{"instances.x", "license.set", "instance.user.delete"}},
		"page 2": {audit.Filter{PageSize: 3, Page: 2}, 0, []string{"instance.org.create"}},
	} {
		evs, next, err := e.svc.ListInstanceEvents(t.Context(), p, tc.f)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, actions(evs), name)
		assert.Equal(t, tc.next, next, name)
	}
	evs, _, err := e.svc.ListInstanceEvents(t.Context(), p, audit.Filter{Action: "instance.user"})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, login, evs[0].ActorLogin)
	assert.Equal(t, map[string]any{"k": "v"}, evs[0].Data)
	_, _, err = e.svc.ListInstanceEvents(t.Context(), p, audit.Filter{Page: -1})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)

	owner := e.a.Principal(e.a.OwnerID)
	agent := p
	agent.AgentID = &e.a.MemberID
	for name, denied := range map[string]principal.Principal{"owner without the flag": owner, "agent run token": agent} {
		_, _, err = e.svc.ListInstanceEvents(t.Context(), denied, audit.Filter{})
		assert.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
	}
	evs, _, err = e.svc.ListEvents(t.Context(), owner, audit.Filter{})
	require.NoError(t, err)
	assert.Equal(t, []string{"instance.of_org"}, actions(evs), "the organization sees its own events only")
}
