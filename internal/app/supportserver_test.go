package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// supportServer is a licensed server with the module compat, a customer, an
// organization B and staff, who works as a temporary admin of the customer. Everybody
// has just confirmed a second factor.
type supportServer struct {
	*lifeServer
	customer, other dbtest.Tenant
	staff, request  uuid.UUID
	owner, support  *http.Client
}

func startSupportServer(t *testing.T) *supportServer {
	t.Helper()
	s := &supportServer{lifeServer: startLifeServer(t)}
	s.customer, s.other = dbtest.NewFullTenant(t, s.pool, "customer"), dbtest.NewFullTenant(t, s.pool, "other")
	s.staff, s.request = dbtest.NewSupport(t, s.pool, s.customer)
	dbtest.GrantSupport(t, s.pool, s.request)
	s.owner, s.support = clientIn(t, s.sys, s.customer.ID, s.customer.Owner), clientIn(t, s.sys, s.customer.ID, s.staff)
	s.exec(t, "UPDATE user_session SET mfa_at = now() WHERE user_id = ANY($1)", []uuid.UUID{s.customer.Owner, s.staff})
	s.quiet(t, s.customer.ID, s.other.ID)
	return s
}

// quiet keeps the jobs of the server from the rows of orgs.
func (s *supportServer) quiet(t *testing.T, orgs ...uuid.UUID) {
	t.Helper()
	s.exec(t, "UPDATE ssh_host SET expiry_notice_for = cert_expires_at WHERE org_id = ANY($1)", orgs)
	s.exec(t, "UPDATE gateway_instance SET last_seen_at = now() + interval '1 day' WHERE org_id = ANY($1)", orgs)
	s.exec(t, "UPDATE audit_sink SET enabled = false WHERE org_id = ANY($1)", orgs)
}

func (s *supportServer) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

func (s *supportServer) insert(t *testing.T, sql string, args ...any) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), sql+" RETURNING id", args...).Scan(&id))
	return id
}

// digest is the md5 of the rows with org by table, and of its organization row.
// (test/tenancy has a wider one, but it imports this package.)
func (s *supportServer) digest(t *testing.T, org uuid.UUID) map[string]string {
	t.Helper()
	rows, err := s.sys.Query(t.Context(), `SELECT c.relname::text, md5(query_to_xml(format('SELECT t.* FROM %I t WHERE t.%I = %L ORDER BY t::text',
			c.relname, a.attname, $1::uuid), true, false, '')::text)
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND NOT a.attisdropped
			AND (a.attname = 'org_id' OR c.relname = 'organization' AND a.attname = 'id')`, org)
	require.NoError(t, err)
	out := map[string]string{}
	var table, sum string
	_, err = pgx.ForEachRow(rows, []any{&table, &sum}, func() error { out[table] = sum; return nil })
	require.NoError(t, err)
	require.Greater(t, len(out), 50)
	return out
}

// TestSupportClosedProcedures: on a built server support gets the one refusal for what
// changes the customer, gives a lasting right or takes data out, and nothing changes in
// either organization. An owner of the customer gets through with the same request.
func TestSupportClosedProcedures(t *testing.T) {
	s := startSupportServer(t)
	c := s.customer
	settings := func(field, value string) string {
		return `{"settings": {"` + field + `": ` + value + `}, "updateMask": "` + field + `"}`
	}
	id := func(id uuid.UUID) string { return `{"id": "` + id.String() + `"}` }
	const sshConfig = `"configJson": "{\"host\": \"srv.example.test\", \"port\": 22, \"login\": \"root\"}"`
	const sshKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJ2lb8Ur3HwPqrVlzPnQ0PXC5o5tXs7ZsNrbTTxcnGJb"
	for _, r := range []struct{ request, body string }{
		{"/werbot.v1.ResourceService/UpdateResource", `{"id": "` + c.Resource.String() + `", "name": "renamed", ` + sshConfig + `}`},
		{"/werbot.v1.ResourceService/UpdateResource", `{"id": "` + c.Resource.String() + `", "name": "renamed", ` + sshConfig + `, "idleTimeout": "600s", "maxDuration": "3600s"}`},
		{"/werbot.v1.ResourceService/SetCredential", `{"resourceId": "` + c.Resource.String() + `", "kind": "password", "value": "c2VjcmV0"}`},
		{"/werbot.v1.ResourceService/ClearHostKey", `{"resourceId": "` + c.Resource.String() + `"}`},
		{"/werbot.v1.SettingsService/UpdateSettings", settings("requireMfa", `"off"`)},
		{"/werbot.v1.SettingsService/UpdateSettings", settings("ssoEnforced", "false")},
		{"/werbot.v1.SettingsService/UpdateSettings", settings("recordingRetention", `"86400s"`)},
		{"/werbot.v1.SettingsService/UpdateSettings", settings("llmBaseUrl", `"https://llm.example.test/v1"`)},
		{"/werbot.v1.TeamService/AddTeamMember", `{"teamId": "` + c.Team.String() + `", "userId": "` + c.Admin.String() + `"}`},
		{"/werbot.v1.AccessService/CreateBinding", `{"subjectType": "user", "subjectId": "` + s.staff.String() + `", "resourceId": "` + c.Resource.String() + `"}`},
		{"/werbot.v1.GatewayService/CreateJoinToken", `{"gatewayId": "` + c.Pool.String() + `"}`},
		{"/werbot.v1.HostService/CreateJoinToken", `{"name": "hosts"}`},
		{"/werbot.v1.AgentService/CreateAgent", `{"name": "claude"}`},
		{"/werbot.v1.AgentProfileService/CreateAgentProfile", `{"agentId": "` + c.Agent.String() + `"}`},
		{"/werbot.v1.SSHKeyService/AddSSHKey", `{"name": "laptop", "publicKey": "` + sshKey + `"}`},
		{"/werbot.v1.CertService/IssueUserCert", `{"publicKey": "` + sshKey + `"}`},
		{"/werbot.v1.OAuthConsentService/ApproveAuthRequest", id(uuid.New())},
		{"/werbot.v1.PolicyService/CreateCustomPolicy", `{"name": "all", "cedar": "permit(principal, action, resource);", "enabled": true}`},
		{"/werbot.v1.PolicyService/DeleteCommandRule", id(c.CommandRule)},
		{"/werbot.v1.LockService/DeleteLock", id(c.Lock)},
		{"/werbot.v1.SecretStoreService/DeleteSecretStore", id(c.SecretStore)},
		{"/werbot.v1.SecretStoreService/GetWorkloadIdentity", `{}`},
		{"/werbot.v1.CAService/StartRotation", `{"purpose": "user"}`},
		{"/werbot.v1.AuditSinkService/Delete", id(c.AuditSink)},
		{"/werbot.v1.OrgStorageService/GetStorage", `{}`},
		{"/werbot.v1.OrgStorageService/SetStorage", `{"endpoint": "https://s3.example.test", "bucket": "mine", "accessKey": "x", "secretAccessKey": "x"}`},
		{"/werbot.v1.OrgExportService/ListExports", `{}`},
		{"/werbot.v1.OrgExportService/StartExport", `{}`},
		{"/werbot.v1.AccessRequestService/Approve", id(c.AccessRequest)},
		{"/werbot.v1.AccessRequestService/ExplainCommand", id(c.AccessRequest)},
		{"/werbot.v1.MemberService/UpdateMemberRole", `{"userId": "` + c.Member.String() + `", "role": "ROLE_ADMIN"}`},
		{"/werbot.v1.ProfileService/ChangePassword", `{"currentPassword": "x", "newPassword": "a new long password"}`},
		{"/werbot.v1.InstanceService/ListOrganizations", `{}`},
		{"/werbot.v1.InstanceService/ListInstanceAdmins", `{}`},
		{"/werbot.v1.InstanceService/RemoveInstanceAdmin", `{"userId": "` + s.staff.String() + `"}`},
		{"/werbot.v1.LicenseService/GetLicense", `{}`},
		{"/werbot.v1.ResourceService/DeleteResource", id(c.Resource)},
		{"GET /api/exports/" + c.Export.String(), ""},
		{"GET /api/sessions/" + c.Session.String() + "/moderate?ticket=" + uuid.NewString(), ""},
		{"GET /api/mcp-upstream/callback?code=x&state=y", ""},
	} {
		before, beforeB := s.digest(t, c.ID), s.digest(t, s.other.ID)
		code, body := s.ask(t, s.support, r.request, r.body)
		assert.Equal(t, http.StatusForbidden, code, "%s: %s", r.request, body)
		if strings.HasPrefix(r.request, "GET ") {
			assert.Equal(t, supportRefused+"\n", body, r.request)
		} else {
			assert.JSONEq(t, `{"code": "permission_denied", "message": "`+supportRefused+`"}`, body, r.request)
		}
		assert.Equal(t, before, s.digest(t, c.ID), r.request)
		assert.Equal(t, beforeB, s.digest(t, s.other.ID), "%s: B", r.request)
		code, body = s.ask(t, s.owner, r.request, r.body)
		assert.NotContains(t, body, supportRefused, "control: %s", r.request)
		assert.NotEqual(t, http.StatusUnauthorized, code, "control: %s", r.request)
		t.Logf("an owner gets %d from %s %.90s", code, r.request, body)
	}
}

// TestSupportServerFollowsDecisions: a built server refuses support exactly the methods
// that supportDecisions of internal/supportaccess closes, by number, and a method that
// does not exist. Connection tests are not asked: without an object they are refused too.
func TestSupportServerFollowsDecisions(t *testing.T) {
	s := startSupportServer(t)
	var refused []string
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			for j := range fd.Services().Get(i).Methods().Len() {
				m := fd.Services().Get(i).Methods().Get(j)
				procedure := "/" + string(m.Parent().FullName()) + "/" + string(m.Name())
				if slices.Contains([]string{testSink, "/werbot.v1.AuthService/Logout"}, procedure) {
					continue
				}
				if _, body := s.ask(t, s.support, procedure, "{}"); strings.Contains(body, supportRefused) {
					refused = append(refused, procedure)
				}
				_, body := s.ask(t, http.DefaultClient, procedure, "{}")
				assert.NotContains(t, body, supportRefused, "%s without a session", procedure)
			}
		}
		return true
	})
	assert.Len(t, refused, 137)
	_, body := s.ask(t, s.support, "/werbot.v1.ResourceService/NewMethod", "{}")
	assert.Contains(t, body, supportRefused)
}

// TestSupportModuleProcedures: the methods and paths of a module, which runs no
// interceptor of the core, are closed to support on a built server, and served to an owner.
func TestSupportModuleProcedures(t *testing.T) {
	s := startSupportServer(t)
	for _, request := range []string{"/werbot.ee.v1.CompatService/Get", "/werbot.ee.v1.CompatService/Set", "GET /api/ee/compat/", "HEAD /api/ee/compat/", "POST /api/ee/compat/x"} {
		s.ok(t, s.owner, request, "{}")
		s.ok(t, s.inB, request, "{}")
		code, body := s.ask(t, s.support, request, "{}")
		assert.Equal(t, http.StatusForbidden, code, request)
		if !strings.HasPrefix(request, "HEAD") {
			assert.Contains(t, body, supportRefused, request)
		}
	}
}

// TestSupportGateOrder: who asks comes before the gate, the state of the organization
// too, and a second factor that is too old after it.
func TestSupportGateOrder(t *testing.T) {
	s := startSupportServer(t)
	revoke := "/werbot.v1.AccessRequestService/RevokeGrant"
	const update, stale = "/werbot.v1.ResourceService/UpdateResource", "UPDATE user_session SET mfa_at = now() - interval '1 hour' WHERE user_id = $1"
	grant := `{"id": "` + s.insert(t, `INSERT INTO access_grant (org_id, user_id, resource_id, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour')`, s.customer.ID, s.staff, s.customer.Resource).String() + `"}`

	_, body := s.ask(t, http.DefaultClient, update, grant)
	assert.NotContains(t, body, supportRefused, "nobody is signed in")
	s.exec(t, stale, s.staff)
	_, body = s.ask(t, s.support, update, grant)
	assert.Contains(t, body, supportRefused, "a closed method does not ask for a second factor")
	_, body = s.ask(t, s.support, revoke, grant)
	assert.Contains(t, body, "mfa", "an open one does")

	s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", s.customer.ID)
	events := func() int {
		return countRows(t, s.sys, "SELECT count(*) FROM audit_event WHERE action IN ('support_access.test', 'session.replay')")
	}
	for _, request := range []string{update, testSink} {
		_, body = s.ask(t, s.support, request, `{"id": "`+s.customer.AuditSink.String()+`"}`)
		assert.Contains(t, body, "organization suspended", request)
	}
	assert.Zero(t, events(), "a request that the state refuses is no test")
	s.ok(t, s.support, "/werbot.v1.SessionService/ListSessions", "{}")
	code, _ := s.ask(t, s.support, "GET /api/recordings/"+s.customer.Session.String()+".cast", "")
	assert.NotEqual(t, http.StatusForbidden, code, "a suspended organization can be read")
	assert.Equal(t, 1, events())
}

// TestSupportOwnOnly: what is only for the person's own objects refuses the id of an
// object of somebody else, although the role admin may use it, and serves the own one.
// Reading shows the objects of others all the same.
func TestSupportOwnOnly(t *testing.T) {
	s := startSupportServer(t)
	c := s.customer
	id := func(id uuid.UUID, more string) string { return `{"id": "` + id.String() + `"` + more + `}` }
	const reason = `, "reason": "done"`
	own := map[string]uuid.UUID{
		"grant": s.insert(t, `INSERT INTO access_grant (org_id, user_id, resource_id, expires_at)
			VALUES ($1, $2, $3, now() + interval '1 hour')`, c.ID, s.staff, c.Resource),
		"request": s.insert(t, `INSERT INTO approval (org_id, kind, requester_user_id, resource_id, status, expires_at)
			VALUES ($1, 'access', $2, $3, 'pending', now() + interval '1 hour')`, c.ID, s.staff, c.Resource),
		"session": s.insert(t, `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind)
			VALUES ($1, $2, $3, $4, $5, '10.0.0.1', 'terminal')`, c.ID, s.staff, c.Resource, c.Pool, c.Instance),
		"challenge": s.insert(t, `INSERT INTO mfa_challenge (org_id, user_id, code, binding, strength, expires_at)
			VALUES ($1, $2, '000001', 'web', 'any', now() + interval '1 hour')`, c.ID, s.staff),
	}
	state := func() []int {
		return []int{countRows(t, s.sys, "SELECT count(*) FROM access_grant WHERE id = $1 AND revoked_at IS NULL", c.Grant),
			countRows(t, s.sys, "SELECT count(*) FROM session WHERE id = $1 AND terminate_requested_at IS NULL", c.Session),
			countRows(t, s.sys, "SELECT count(*) FROM approval WHERE id = $1 AND status = 'pending'", c.AccessRequest)}
	}
	for _, r := range []struct {
		procedure     string
		foreign, mine uuid.UUID
		more          string
		status        int
	}{
		{"/werbot.v1.AccessRequestService/RevokeGrant", c.Grant, own["grant"], reason, http.StatusForbidden},
		{"/werbot.v1.SessionService/TerminateSession", c.Session, own["session"], reason, http.StatusNotFound},
		{"/werbot.v1.AccessRequestService/Cancel", c.AccessRequest, own["request"], "", http.StatusNotFound},
		{"/werbot.v1.MFAChallengeService/GetChallenge", c.MFAChallenge, own["challenge"], "", http.StatusNotFound},
	} {
		s.ok(t, s.support, r.procedure, id(r.mine, r.more))
		before := state()
		code, body := s.ask(t, s.support, r.procedure, id(r.foreign, r.more))
		assert.Equal(t, r.status, code, "%s: %s", r.procedure, body)
		assert.NotContains(t, body, supportRefused, "%s: the rule of a member decides", r.procedure)
		assert.Equal(t, before, state(), r.procedure)
		b := map[string]uuid.UUID{"RevokeGrant": s.other.Grant, "TerminateSession": s.other.Session, "Cancel": s.other.AccessRequest, "GetChallenge": s.other.MFAChallenge}
		_, method, _ := strings.Cut(strings.TrimPrefix(r.procedure, "/"), "/")
		code, _ = s.ask(t, s.support, r.procedure, id(b[method], r.more))
		assert.Equal(t, http.StatusNotFound, code, "%s of B", r.procedure)
	}
	code, _ := s.ask(t, s.support, "/werbot.v1.MFAChallengeService/ConfirmChallenge", id(c.MFAChallenge, `, "webauthnAssertion": "eA=="`))
	assert.Equal(t, http.StatusNotFound, code, "the challenge of somebody else")
	code, _ = s.ask(t, s.support, "/werbot.v1.AuthService/SwitchOrganization", `{"orgId": "`+s.other.ID.String()+`"}`)
	assert.Equal(t, http.StatusNotFound, code, "no member of B")

	assert.Contains(t, s.ok(t, s.support, "/werbot.v1.SessionService/ListSessions", "{}"), c.Session.String())
	assert.Contains(t, s.ok(t, s.support, "/werbot.v1.AccessRequestService/ListGrants", "{}"), c.Grant.String())
	assert.NotContains(t, s.ok(t, s.support, "/werbot.v1.SSHKeyService/ListSSHKeys", "{}"), c.SSHKey.String())
	assert.Contains(t, s.ok(t, s.support, "/werbot.v1.AuthService/GetSession", "{}"), "ROLE_ADMIN", "the page shows the role of the access")

	s.ok(t, s.owner, "/werbot.v1.AccessRequestService/RevokeGrant", id(c.Grant, reason))
	s.ok(t, s.owner, "/werbot.v1.SessionService/TerminateSession", id(c.Session, reason))
	assert.Equal(t, []int{0, 0, 1}, state(), "control: a manager of the customer may")
}
