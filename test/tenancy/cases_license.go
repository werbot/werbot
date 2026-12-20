package tenancy

import (
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/sdk"
)

// licenseOnly is the case of a LicenseService method, which manages the
// license of the whole installation: A's owner is no instance admin, so the
// request of templateJSON gets PermissionDenied and the license stays.
func licenseOnly(templateJSON string) CaseFunc {
	return func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		t.Helper()
		if licenseRows(t, e) == "" {
			e.Srv.SetLicense(t, []sdk.Feature{sdk.FeatureSAML}, time.Now().AddDate(1, 0, 0))
			t.Cleanup(func() { e.Srv.DeleteLicense(t) })
		}
		get := m.Parent().(protoreflect.ServiceDescriptor).Methods().ByName("GetLicense")
		admin := probe{as: func(testing.TB) *http.Client { return e.Srv.Client }}
		require.NoError(t, call(t, e.Srv, admin, get, request(t, get, "", nil)).err, "control: the instance admin")

		before := licenseRows(t, e)
		require.NotEmpty(t, before, "control: a license to change")
		got := call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, request(t, m, templateJSON, nil))
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(got.err))
		assert.ErrorContains(t, got.err, "instance admin required")
		assert.Equal(t, before, licenseRows(t, e), "the license changed")
	}
}

// licenseRows are the stored licenses: id and payload digest; "" for none.
func licenseRows(t testing.TB, e Env) (rows string) {
	t.Helper()
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(),
		"SELECT coalesce(string_agg(id || ' ' || md5(payload), ',' ORDER BY id), '') FROM license").Scan(&rows))
	return rows
}
