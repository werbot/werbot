package tenancy

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Support access: the owner of an organization decides about the requests to it, and
// the person who asks ends the own access. A request of B is not found from A.
func init() {
	const service = "/werbot.v1.SupportAccessService/"
	Case(service+"RequestAccess", requestAccess)
	Case(service+"ListRequests", listSupport)
	Case(service+"EndAccess", endAccess)
	for method, active := range map[string]bool{"GetRequest": false, "ApproveRequest": false, "DenyRequest": false, "RevokeAccess": true} {
		Case(service+method, func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
			_, own := supportOf(t, e, e.A, active)
			_, foreign := supportOf(t, e, e.B, active)
			foreignSupport(t, e, m, probe{caller: e.A, user: e.A.Owner}, foreign, own)
		})
	}
}

// supportOf adds a request to tn by a new instance admin, who is a member of the
// organization of the server; active: the access goes on.
func supportOf(t testing.TB, e Env, tn werbottest.Tenant, active bool) (staff, request uuid.UUID) {
	t.Helper()
	staff, request = dbtest.NewSupport(t, e.Srv.Pool, tn)
	_, err := e.Srv.Pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.Srv.OrgID, staff)
	require.NoError(t, err)
	if active {
		dbtest.GrantSupport(t, e.Srv.Pool, request)
	}
	return staff, request
}

// foreignSupport sends the id of B's request as p, which is not found and changes
// nothing in B, and then, as the control, that of own.
func foreignSupport(t *testing.T, e Env, m protoreflect.MethodDescriptor, p probe, foreign, own uuid.UUID) {
	t.Helper()
	before := Digest(t, e.Srv.Pool, e.B.ID)
	ask := func(id uuid.UUID) outcome {
		return call(t, e.Srv, p, m, request(t, m, `{"id": "`+id.String()+`"}`, nil))
	}
	got := ask(foreign)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(got.err))
	require.NoError(t, attackErr(got, traceOf(e)))
	control := ask(own)
	require.NoError(t, control.err, "control")
	assert.Contains(t, control.body, own.String())
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
}

// endAccess: neither the owner of A nor the person who supports A ends an access to B.
func endAccess(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	staff, own := supportOf(t, e, e.A, true)
	_, foreign := supportOf(t, e, e.B, true)
	got := call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, request(t, m, `{"id": "`+foreign.String()+`"}`, nil))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(got.err))
	foreignSupport(t, e, m, probe{caller: e.A, user: staff}, foreign, own)
}

// listSupport: the owner of A reads the requests to A, the person the own ones.
func listSupport(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	staff, own := supportOf(t, e, e.A, false)
	_, foreign := supportOf(t, e, e.B, false)
	before := Digest(t, e.Srv.Pool, e.B.ID)
	for body, p := range map[string]probe{"{}": {caller: e.A, user: e.A.Owner}, `{"mine": true}`: {caller: werbottest.Tenant{ID: e.Srv.OrgID}, user: staff}} {
		got := call(t, e.Srv, p, m, request(t, m, body, nil))
		require.NoError(t, got.err, body)
		require.NoError(t, attackErr(got, traceOf(e)), body)
		assert.Contains(t, got.body, own.String(), body)
		assert.NotContains(t, got.body, foreign.String(), body)
	}
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
}

// requestAccess: the owner of A, no instance admin, asks for no access to B. An
// instance admin does for A and learns no more than its name.
func requestAccess(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	staff, over := supportOf(t, e, e.A, true)
	dbtest.EndSupport(t, e.Srv.Pool, over)
	before := Digest(t, e.Srv.Pool, e.B.ID)
	ask := func(p probe, tn werbottest.Tenant) outcome {
		return call(t, e.Srv, p, m, request(t, m, `{"orgId": "`+tn.ID.String()+`", "reason": "A session does not start", "role": "ROLE_ADMIN", "duration": "3600s"}`, nil))
	}
	got := ask(probe{caller: e.A, user: e.A.Owner}, e.B)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(got.err))
	assert.ErrorContains(t, got.err, "instance admin required")
	require.NoError(t, attackErr(got, traceOf(e)))
	control := ask(probe{caller: werbottest.Tenant{ID: e.Srv.OrgID}, user: staff}, e.A)
	require.NoError(t, control.err, "control")
	assert.Contains(t, control.body, e.A.Name)
	for _, id := range []uuid.UUID{e.A.Owner, e.A.Admin, e.A.Member} {
		assert.NotContains(t, control.body, id.String())
	}
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
}
