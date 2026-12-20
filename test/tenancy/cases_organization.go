package tenancy

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Organization: its email domains. The servers of tests look no TXT record
// up (app.DisableFeedDownloads).
func init() {
	Case("/werbot.v1.OrganizationService/ListDomains", spec{answer: func(t testing.TB, e Env, body string) {
		assert.Contains(t, body, e.A.DomainName, "control: A's domain")
		assert.NotContains(t, body, e.B.DomainName)
	}}.run)
	Case("/werbot.v1.OrganizationService/AddDomain", addDomain)
	Case("/werbot.v1.OrganizationService/VerifyDomain", foreignDomain)
	Case("/werbot.v1.OrganizationService/DeleteDomain", foreignDomain)
}

// addDomain: A claims the domain B holds verified; only a row of A appears,
// not verified.
func addDomain(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	spec{tmpl: func(_ testing.TB, _ Env, tn werbottest.Tenant) string {
		if tn.ID == e.B.ID {
			return `{"domain": "` + e.B.DomainName + `"}`
		}
		return `{"domain": "` + uuid.NewString() + `.example.test"}`
	}}.run(t, e, m)

	rows, err := e.Srv.Pool.Query(t.Context(), "SELECT org_id, verified_at IS NOT NULL FROM org_domain WHERE domain = $1", e.B.DomainName)
	require.NoError(t, err)
	var org uuid.UUID
	var verified bool
	got := map[uuid.UUID]bool{}
	_, err = pgx.ForEachRow(rows, []any{&org, &verified}, func() error {
		got[org] = verified
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]bool{e.A.ID: false, e.B.ID: true}, got, "B's verified domain and A's claim")
}

// foreignDomain is Auto plus the code: a domain of B is NotFound.
func foreignDomain(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	Auto(t, e, m)
	got := call(t, e.Srv, probe{caller: e.A, user: e.A.Owner}, m, request(t, m, "", e.BIDs))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(got.err))
}
