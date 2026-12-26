package tenancy

import (
	"context"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Organization: its email domains and a new one. The servers of tests look no
// TXT record up (app.DisableFeedDownloads).
func init() {
	Case("/werbot.v1.OrganizationService/CreateOrganization", createOrganization)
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

// createOrganization: A's owner creates an organization of their own, also
// with B's name; neither A nor B changes.
func createOrganization(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	setCreation := func(ctx context.Context, who string) {
		_, err := e.Srv.Pool.Exec(ctx, "UPDATE installation SET org_creation = $1", who)
		require.NoError(t, err)
	}
	setCreation(t.Context(), "users")
	t.Cleanup(func() { setCreation(context.WithoutCancel(t.Context()), "admins") })
	owner := e.Srv.ClientAs(t, e.A, e.A.Owner) // before A's digest: the session is a row of A
	quiet(t, e.Srv.Pool, e.A)                  // the digest of A counts what the jobs of the server write
	before := [2]map[string]string{Digest(t, e.Srv.Pool, e.A.ID), Digest(t, e.Srv.Pool, e.B.ID)}

	got := call(t, e.Srv, probe{as: func(testing.TB) *http.Client { return owner }}, m, request(t, m, `{"name": "`+e.B.Name+`"}`, nil))
	require.NoError(t, got.err)
	for _, tn := range []werbottest.Tenant{e.A, e.B} {
		assert.NotContains(t, got.body, tn.ID.String())
	}
	assert.NoError(t, Changed(before[0], Digest(t, e.Srv.Pool, e.A.ID)), "A")
	assert.NoError(t, Changed(before[1], Digest(t, e.Srv.Pool, e.B.ID)), "B")
	var owned int
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `SELECT count(*) FROM organization o JOIN membership m ON m.org_id = o.id
		WHERE o.name = $1 AND m.user_id = $2 AND m.role = 'owner' AND o.id <> $3`, e.B.Name, e.A.Owner, e.B.ID).Scan(&owned))
	assert.Equal(t, 1, owned, "control: A's owner has the new organization")
}
