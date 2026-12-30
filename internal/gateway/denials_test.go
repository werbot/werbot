package gateway

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A refused child says where it was to run before what, whole however long the
// command is.
func TestChildDenialNamesTarget(t *testing.T) {
	e := newChildEnv(t)
	e.setPolicies(t, pipePolicies+`forbid (principal, action, resource) when { context.kind == "exec" };`)
	place := strings.Repeat("p", maxChildTarget)
	for _, tc := range []struct{ target, command, want string }{
		{"default/web/app", "sh -c id", "default/web/app sh -c id"},
		{place, strings.Repeat("c", 2000), place + " " + strings.Repeat("c", 1023-maxChildTarget)},
		{"", "id", "id"},
	} {
		require.ErrorIs(t, e.refused(t, ChildRequest{Kind: KindExec, Target: tc.target, Command: tc.command}), ErrDenied)
		ds := e.p.denials.take()
		require.Len(t, ds, 1)
		assert.Equal(t, tc.want, ds[0].GetTarget())
	}
}

// The same for the command of an agent; one without a parent stays the command.
func TestAgentChildDenialNamesTarget(t *testing.T) {
	e, a := newAgentEnv(t)
	r := e.cmdReq("x", KindExec, "id")
	r.Target = "default/web/app"
	req := AccessRequest{User: User{Agent: &Agent{RunID: uuid.New()}}}
	e.p.deny(t.Context(), r, req, ErrDenied)
	r.parent = &parentRef{}
	e.p.deny(t.Context(), r, req, ErrDenied)
	got := a.recorded()
	require.Len(t, got, 2)
	assert.Equal(t, [2]string{"id", "default/web/app id"}, [2]string{got[0].command, got[1].command})
}
