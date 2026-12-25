package app

import (
	"cmp"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// readingProcedures are the methods of werbot.v1 that the gate takes for reading
// ones by their name, and VerifyRecording.
func readingProcedures() (out []string) {
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				name := string(sd.Methods().Get(j).Name())
				if strings.HasPrefix(name, "Get") || strings.HasPrefix(name, "List") || name == "VerifyRecording" {
					out = append(out, string(sd.FullName())+"/"+name)
				}
			}
		}
		return true
	})
	return out
}

// rowsOf counts the rows of org in each table that names an organization.
func (s *lifeServer) rowsOf(t *testing.T, org uuid.UUID) map[string]int {
	t.Helper()
	rows, err := s.sys.Query(t.Context(), `SELECT c.table_name,
			(xpath('//n/text()', query_to_xml(format('SELECT count(*) AS n FROM public.%I WHERE org_id = %L', c.table_name, $1::text), false, true, '')))[1]::text::int
		FROM information_schema.columns c JOIN information_schema.tables USING (table_schema, table_name)
		WHERE c.table_schema = 'public' AND c.column_name = 'org_id' AND table_type = 'BASE TABLE'`, org.String())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var table string
		var n int
		require.NoError(t, rows.Scan(&table, &n))
		out[table] = n
	}
	require.NoError(t, rows.Err())
	return out
}

// TestReadingMakesNoRows: in a suspended organization and in one that waits for its
// deletion no reading method of the core makes a row. In an active one the first
// ListCAs does: it makes the certificate authorities. The test counts rows: it sees
// neither a row that changes nor a table without org_id.
func TestReadingMakesNoRows(t *testing.T) {
	s := startLifeServer(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := s.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	for _, state := range []string{"suspended", "pending_deletion", "active"} {
		tn := dbtest.NewTenant(t, s.pool, "tenant")
		exec("UPDATE users SET instance_admin = true WHERE id = $1", tn.Owner)
		exec(`UPDATE organization SET state = $2::text, purge_after = CASE $2::text WHEN 'pending_deletion' THEN now() + interval '30 days' END
			WHERE id = $1`, tn.ID, state)
		owner := s.freshClientIn(t, tn.ID, tn.Owner)
		_, support := dbtest.NewSupport(t, s.pool, tn)
		exec(`INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris)
			VALUES ($1, $2::uuid, $2::uuid::text, 'x', 'x', '{https://app.example.test/cb}')`, tn.ID, tn.Resource)
		before := s.rowsOf(t, tn.ID)
		require.Greater(t, len(before), 60, "control: the tables")
		require.Zero(t, before["org_ca"], "control: no certificate authority yet")
		if state == "active" {
			s.ok(t, owner, "/werbot.v1.CAService/ListCAs", "{}")
			assert.Equal(t, 3, s.rowsOf(t, tn.ID)["org_ca"], "control: the rows are seen")
			continue
		}

		bodies, refused := readingBodies(tn), []string{}
		var login uuid.UUID
		require.NoError(t, s.sys.QueryRow(t.Context(), `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, expires_at)
			VALUES ('werbot-cli', 'http://127.0.0.1/cb', 'x', '{}', now() + interval '10 minutes') RETURNING id`).Scan(&login))
		bodies["OAuthConsentService/GetAuthRequest"] = `{"id": "` + login.String() + `"}`
		bodies["SupportAccessService/GetRequest"] = byID(support)
		for _, procedure := range readingProcedures() {
			method := strings.TrimPrefix(procedure, "werbot.v1.")
			if code, _ := s.ask(t, owner, "/"+procedure, cmp.Or(bodies[method], "{}")); code != http.StatusOK {
				refused = append(refused, method)
			}
			require.Equal(t, before, s.rowsOf(t, tn.ID), "%s: %s", state, method)
		}
		assert.ElementsMatch(t, []string{"SecretStoreService/GetWorkloadIdentity", "AppService/GetSAMLIdP", // make a certificate authority or a key, so the gate refuses them
			"AgentService/ListProxyTools", "ResourceService/ListAccessibleResources"}, // for an agent; the key of the gateway is a placeholder
			refused, "every other method ran")
		exec("UPDATE resource SET gateway_id = NULL WHERE org_id = $1", tn.ID)
		exec("DELETE FROM gateway WHERE org_id = $1", tn.ID)
		before = s.rowsOf(t, tn.ID)
		s.ok(t, owner, "/werbot.v1.ResourceService/ListAccessibleResources", "{}")
		assert.Equal(t, before, s.rowsOf(t, tn.ID), "%s: ListAccessibleResources", state)
	}
}

// readingBodies are the requests of the methods that need an id.
func readingBodies(tn dbtest.Tenant) map[string]string {
	id := func(field string, v uuid.UUID) string { return `{"` + field + `": "` + v.String() + `"}` }
	return map[string]string{
		"AccessRequestService/GetRequest":             id("id", tn.AccessRequest),
		"AgentService/GetRun":                         id("id", tn.AgentRun),
		"AppService/GetOIDCClient":                    id("resourceId", tn.Resource),
		"AuditService/GetEvent":                       id("id", tn.AuditEvent),
		"GatewayService/ListJoinTokens":               id("gatewayId", tn.Pool),
		"IdentityProviderService/GetIdentityProvider": id("id", tn.IDP),
		"MCPToolService/ListPins":                     id("resourceId", tn.Resource),
		"MFAChallengeService/GetChallenge":            id("id", tn.MFAChallenge),
		"OrgExportService/GetExport":                  id("id", tn.Export),
		"PolicyService/GetResourceRules":              id("resourceId", tn.Resource),
		"ResourceService/GetResource":                 id("id", tn.Resource),
		"SessionService/GetSession":                   id("id", tn.Session),
		"SessionService/VerifyRecording":              id("sessionId", tn.Session),
	}
}
