package app

import (
	"cmp"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/internal/connector"
)

const (
	planted    = "PLANTED"
	plantedURL = "https://h.example.test:8443/" + planted + "/x?token=" + planted
)

// textColumns are the columns of the database that hold the text of commands, queries or
// arguments by their name. plantText writes into each of them.
var textColumns = []string{"agent_tool_call.arguments", "approval.command", "approval.explanation", "approval_plan_step.text",
	"query_event.text", "session.command", "stream_ticket.command"}

// plantText puts planted where the customer has the text of a command, a query or an
// argument, and in the path and query of its addresses.
func (s *supportServer) plantText(t *testing.T) {
	t.Helper()
	c := s.customer
	rows, err := s.sys.Query(t.Context(), `SELECT table_name || '.' || column_name FROM information_schema.columns JOIN information_schema.tables USING (table_schema, table_name)
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name !~ '_[0-9]{6}$'
			AND column_name ~ 'command|query|sql|statement|argument|explanation|^text$' AND data_type IN ('text', 'jsonb') ORDER BY 1`)
	require.NoError(t, err)
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, textColumns, columns, "plant a text in a new column")

	s.exec(t, "UPDATE session SET kind = 'exec', command = $2 WHERE org_id = $1", c.ID, planted)
	s.exec(t, "UPDATE stream_ticket SET mode = 'exec', session_id = NULL, resource_id = $3, agent_run_id = $4, command = $2 WHERE org_id = $1",
		c.ID, planted, c.Resource, c.AgentRun)
	s.exec(t, "UPDATE query_event SET text = $2, error = $2 WHERE org_id = $1", c.ID, planted)
	s.exec(t, "UPDATE agent_tool_call SET arguments = jsonb_build_object('command', $2::text) WHERE org_id = $1", c.ID, planted)
	s.exec(t, "UPDATE approval_plan_step SET text = $2 WHERE org_id = $1", c.ID, planted)
	s.exec(t, "UPDATE approval SET kind = 'plan', agent_run_id = $3, command = $2, explanation = $2 WHERE id = $1", c.AccessRequest, planted, c.AgentRun)
	s.exec(t, `UPDATE audit_event SET action = 'session.command_denied', data = jsonb_build_object('command', $2::text) WHERE id = $1`, c.AuditEvent, planted)
	s.exec(t, `INSERT INTO audit_event (org_id, actor_kind, action, target_type, target_id, data)
		VALUES ($1, 'gateway', 'session.deny', 'resource', 'web', jsonb_build_object('kind', 'terminal', 'target', $2::text, 'agent_run_id', $3::text)),
			($1, 'user', 'secret_store.update', 'secret_store', 'x', jsonb_build_object('address', $4::text))`, c.ID, planted, c.AgentRun, plantedURL)

	s.exec(t, `UPDATE resource SET type = 'mcp', category = 'applications', preset_id = NULL,
		config = jsonb_build_object('url', $2::text, 'authMode', 'assertion', 'assertionAudience', $2::text) WHERE id = $1`, c.Resource, plantedURL)
	s.exec(t, "UPDATE audit_sink SET config = jsonb_build_object('url', $2::text, 'ca_pem', $3::text) WHERE org_id = $1", c.ID, plantedURL, planted)
	s.exec(t, "UPDATE secret_store SET address = $2, auth_config = jsonb_build_object('platform_url', $2::text) WHERE org_id = $1", c.ID, plantedURL)
	s.exec(t, "UPDATE org_setting SET llm_base_url = $2 WHERE org_id = $1", c.ID, plantedURL)
}

// TestSupportReadsNoText: on a built server no reading method that support may call shows
// the text of a command or more of an address than its place. The same methods show it
// to an owner of the customer, and to support nothing of organization B.
func TestSupportReadsNoText(t *testing.T) {
	s := startSupportServer(t)
	s.plantText(t)
	before := s.digest(t, s.other.ID)
	bodies := readingBodies(s.customer)
	bodies["AccessRequestService/ListRequests"] = `{"scope": "REQUEST_SCOPE_ALL"}`
	var shown []string
	opened := 0
	for _, procedure := range readingProcedures() {
		method := strings.TrimPrefix(procedure, "werbot.v1.")
		body := cmp.Or(bodies[method], "{}")
		code, seen := s.ask(t, s.support, "/"+procedure, body)
		assert.NotContains(t, seen, planted, method)
		if strings.Contains(seen, supportRefused) {
			continue
		}
		opened++
		if _, all := s.ask(t, s.owner, "/"+procedure, body); strings.Contains(all, planted) {
			assert.Equal(t, http.StatusOK, code, method)
			shown = append(shown, method)
		}
	}
	assert.Greater(t, opened, 45)
	slices.Sort(shown)
	assert.Equal(t, []string{"AccessRequestService/GetRequest", "AccessRequestService/ListRequests", "AgentService/GetRun", "AuditService/GetEvent",
		"AuditService/ListEvents", "AuditSinkService/List", "ResourceService/GetResource", "ResourceService/ListResources",
		"SecretStoreService/ListSecretStores", "SessionService/GetSession", "SessionService/ListSessions", "SettingsService/GetSettings"}, shown,
		"control: what an owner reads in these methods support does not")
	assert.Equal(t, before, s.digest(t, s.other.ID))
}

// TestSupportMarkForCustomer: the customer reads on a built server which sessions are of
// support, and support reads the command of its own one.
func TestSupportMarkForCustomer(t *testing.T) {
	s := startSupportServer(t)
	s.plantText(t)
	own := s.insert(t, `INSERT INTO session (org_id, user_id, resource_id, client_ip, kind, command, support_request_id)
		VALUES ($1, $2, $3, '10.0.0.1', 'exec', 'uptime', $4)`, s.customer.ID, s.staff, s.customer.Resource, s.request)
	const get = "/werbot.v1.SessionService/GetSession"
	mark := `"supportRequestId":"` + s.request.String() + `"`
	assert.Contains(t, s.ok(t, s.owner, get, idBody(own)), mark)
	assert.NotContains(t, s.ok(t, s.owner, get, idBody(s.customer.Session)), "supportRequestId")
	assert.Contains(t, s.ok(t, s.owner, "/werbot.v1.SessionService/ListSessions", "{}"), mark)

	seen := s.ok(t, s.support, get, idBody(own))
	assert.Contains(t, seen, `"command":"uptime"`)
	assert.NotContains(t, seen, "textHidden")
	assert.Contains(t, s.ok(t, s.support, get, idBody(s.customer.Session)), `"textHidden":true`)
	assert.NotContains(t, s.ok(t, s.owner, get, idBody(s.customer.Session)), "textHidden")
}

// TestSupportConfigFieldsAreDecided asks whether support may read a new text field of a
// connector config. inventory.supportFields cuts partFields, which it finds only at the
// top of a config.
func TestSupportConfigFieldsAreDecided(t *testing.T) {
	partFields := strings.Fields("assertion_audience ca_pem server upstream url")
	wholeFields := strings.Fields("acs_url agent_login agent_username allowed_databases auth_db auth_mode classes database groups host " +
		"jwt_claims key login mode name_id_format oauth_client_id oauth_scopes pattern preset replica_set role secret_tables slug sp_entity_id sslmode team_id tenant_id tls_mode username value")
	found := map[string]bool{}
	for _, typ := range connector.Types() {
		if typ.Name == "echo" { // a fake of these tests
			continue
		}
		var walk func(m protoreflect.MessageDescriptor, top bool)
		walk = func(m protoreflect.MessageDescriptor, top bool) {
			for i := range m.Fields().Len() {
				switch f := m.Fields().Get(i); f.Kind() {
				case protoreflect.MessageKind:
					walk(f.Message(), false)
				case protoreflect.StringKind, protoreflect.BytesKind:
					found[string(f.Name())] = true
					assert.True(t, !slices.Contains(partFields, string(f.Name())) || top && f.Kind() == protoreflect.StringKind && !f.IsList(),
						"%s: support reads %s whole", typ.Name, f.FullName())
				}
			}
		}
		walk(typ.NewConfig().ProtoReflect().Descriptor(), true)
	}
	assert.ElementsMatch(t, slices.Concat(partFields, wholeFields), slices.Collect(maps.Keys(found)), "decide whether support may read a new field")
}
