package identity

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestOrganizationParent: the session and the list of the caller name the parent of a child
// organization by its id, also to somebody who is no member of the parent.
func TestOrganizationParent(t *testing.T) {
	s := newLimitStand(t)
	h, child, other := NewHandler(s.svc), s.child(s.a, "Child"), s.child(s.b, "Child of B")
	alice, _ := principal.From(s.alice)
	join(t, s.pool, child, alice.UserID, principal.RoleOwner)
	seedUser(t, s.pool, child, "carl", principal.RoleMember)
	seedUser(t, s.pool, other, "zoe", principal.RoleOwner)
	carl, _ := loginCtx(t, s.svc, "carl")
	zoe, _ := loginCtx(t, s.svc, "zoe")
	inChild := principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, alice.UserID, child)))

	for _, c := range []struct {
		who    string
		ctx    context.Context
		parent string
		list   map[string]string // the parent of each organization by name
	}{
		{"parent", s.alice, "", map[string]string{"acme": "", "Child": s.a.String()}},
		{"child", inChild, s.a.String(), map[string]string{"acme": "", "Child": s.a.String()}},
		{"member of the child alone", carl, s.a.String(), map[string]string{"Child": s.a.String()}},
		{"B", s.olga, "", map[string]string{"other": ""}},
		{"child of B", zoe, s.b.String(), map[string]string{"Child of B": s.b.String()}},
	} {
		session, err := h.GetSession(c.ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
		require.NoError(t, err, c.who)
		assert.Equal(t, c.parent, session.Msg.GetOrganization().GetParentId(), c.who)
		mine, err := h.ListMyOrganizations(c.ctx, connect.NewRequest(&werbotv1.ListMyOrganizationsRequest{}))
		require.NoError(t, err, c.who)
		got := map[string]string{}
		for _, o := range mine.Msg.GetOrganizations() {
			got[o.GetName()] = o.GetParentId()
		}
		assert.Equal(t, c.list, got, c.who)
	}
}
