package tenancy

import (
	"context"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Life of an organization: its owner deletes and restores the own one and has no
// field to name another; the instance admin changes any.
func init() {
	Case("/werbot.v1.OrganizationService/DeleteOrganization", deleteOrganization)
	Case("/werbot.v1.OrganizationService/RestoreOrganization", restoreOrganization)
	for method, before := range map[string]string{"SuspendOrganization": "active", "ResumeOrganization": "suspended", "DeleteOrganization": "active"} {
		Case("/werbot.v1.InstanceService/"+method, func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
			releaseHold(t, e) // before: only an active organization releases one
			setState(t.Context(), t, e, e.A.ID, before, nil)
			instanceOnly(spec{tmpl: func(_ testing.TB, _ Env, tn werbottest.Tenant) string { return `{"orgId": "` + tn.ID.String() + `"}` }})(t, e, m)
			assert.NotEqual(t, before, stateOf(t, e, e.A.ID), "control: A changed")
			assert.Equal(t, "active", stateOf(t, e, e.B.ID))
		})
	}
}

// setState writes the state of org; one that is deleted was deleted by user.
func setState(ctx context.Context, t testing.TB, e Env, org uuid.UUID, state string, user *uuid.UUID) {
	t.Helper()
	_, err := e.Srv.Pool.Exec(ctx, `UPDATE organization SET state = $2, deleted_by = $3,
		purge_after = CASE WHEN $2 = 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1`, org, state, user)
	require.NoError(t, err)
}

func stateOf(t testing.TB, e Env, org uuid.UUID) (state string) {
	t.Helper()
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), "SELECT state FROM organization WHERE id = $1", org).Scan(&state))
	return state
}

// releaseHold ends the legal hold a module seeded for A, by the RPC of the
// module: a hold keeps an organization from its deletion.
func releaseHold(t *testing.T, e Env) {
	t.Helper()
	if _, ok := e.AIDs["LegalHoldService.id"]; !ok {
		return
	}
	m := methods()["/werbot.ee.v1.LegalHoldService/Release"]
	require.NoError(t, call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, request(t, m, "", e.AIDs)).err)
}

// deleteOrganization: the name of B deletes neither B nor A, that of A only A.
func deleteOrganization(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	before := Digest(t, e.Srv.Pool, e.B.ID)
	del := func(name string) outcome {
		return call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, request(t, m, `{"confirmName": "`+name+`"}`, nil))
	}
	if _, held := e.AIDs["LegalHoldService.id"]; held {
		assert.ErrorContains(t, del(e.A.Name).err, "organization has an active legal hold")
	}
	releaseHold(t, e)
	got := del(e.B.Name)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(got.err))
	require.NoError(t, attackErr(got, traceOf(e)))
	assert.Equal(t, "active", stateOf(t, e, e.A.ID))
	got = del(e.A.Name)
	require.NoError(t, got.err, "control")
	require.NoError(t, attackErr(got, traceOf(e)))
	assert.Equal(t, "pending_deletion", stateOf(t, e, e.A.ID))
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
}

// restoreOrganization: A's owner restores A while B stays deleted. Then B is as
// the other cases need it.
func restoreOrganization(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	setState(t.Context(), t, e, e.A.ID, "pending_deletion", &e.A.Owner)
	setState(t.Context(), t, e, e.B.ID, "pending_deletion", &e.B.Owner)
	t.Cleanup(func() { setState(context.WithoutCancel(t.Context()), t, e, e.B.ID, "active", nil) })
	before := Digest(t, e.Srv.Pool, e.B.ID)
	hc := e.Srv.ClientAs(t, e.A, e.A.Owner)
	restore := func() outcome {
		return call(t, e.Srv, probe{as: func(testing.TB) *http.Client { return hc }}, m, request(t, m, "", nil))
	}
	require.NoError(t, restore().err, "control")
	assert.Equal(t, "active", stateOf(t, e, e.A.ID))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(restore().err), "A is active and B is not in reach")
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
}
