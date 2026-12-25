package tenancy

import (
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Instance: the installation belongs to instance admins.
func init() {
	for method, tmpl := range map[string]func(testing.TB, Env, werbottest.Tenant) string{
		"ListOrganizations": nil, "GetInstanceSettings": nil, "ListInstanceAudit": nil, "ListInstanceAdmins": nil,
		"CreateOrganization": func(t testing.TB, e Env, tn werbottest.Tenant) string {
			return `{"name": "` + uuid.NewString() + `", "ownerEmail": "` + emailOf(t, e, tn.Owner) + `"}`
		},
		"UpdateInstanceSettings": fixed(`{"settings": {"orgCreation": "admins"}, "updateMask": "orgCreation"}`),
		"DeleteUser": func(t testing.TB, e Env, tn werbottest.Tenant) string {
			return `{"email": "` + emailOf(t, e, tn.Member) + `"}`
		},
		"RemoveInstanceAdmin": func(t testing.TB, e Env, tn werbottest.Tenant) string {
			_, err := e.Srv.Pool.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", tn.Admin)
			require.NoError(t, err)
			return `{"userId": "` + tn.Admin.String() + `"}`
		},
	} {
		Case("/werbot.v1.InstanceService/"+method, instanceOnly(spec{tmpl: tmpl}))
	}
}

// instanceOnly is the case of an InstanceService method: after the instance
// admin's call about A (the control) the same call about B by A's owner, no
// instance admin, gets PermissionDenied; B and the installation stay.
func instanceOnly(s spec) CaseFunc {
	return func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		t.Helper()
		admin := probe{as: func(testing.TB) *http.Client { return e.Srv.Client }}
		require.NoError(t, call(t, e.Srv, admin, m, request(t, m, s.template(t, e, e.A), nil)).err, "control: the instance admin")

		attack := request(t, m, s.template(t, e, e.B), nil)
		before, rows := Digest(t, e.Srv.Pool, e.B.ID), installationRows(t, e)
		got := call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, attack)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(got.err))
		assert.ErrorContains(t, got.err, "instance admin required")
		assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
		assert.Equal(t, rows, installationRows(t, e), "the installation changed")
	}
}

// installationRows are the organizations with their state, the instance admins, the
// settings and the number of events of the installation.
func installationRows(t testing.TB, e Env) (rows string) {
	t.Helper()
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `SELECT concat_ws(' ', (SELECT org_creation FROM installation),
		(SELECT count(*) FROM audit_event WHERE org_id IS NULL), (SELECT string_agg(id::text || state, ',' ORDER BY id) FROM organization),
		(SELECT string_agg(id::text, ',' ORDER BY id) FROM users WHERE instance_admin))`).Scan(&rows))
	return rows
}

func emailOf(t testing.TB, e Env, user uuid.UUID) (email string) {
	t.Helper()
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", user).Scan(&email))
	return email
}
