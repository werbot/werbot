package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// blockedPaths says for each pattern of the public mux whether a signed-in member of a
// blocked organization gets through, and why: "closed", or "open: " and the reason. A new
// path needs a line here. The methods have the same table, blockedOpen of internal/orglife.
// The paths of modules, /api/ee/, are closed (TestBlockClosesReading); werbot-ee decides
// about those that find the organization without a sign-in.
var blockedPaths = map[string]string{
	"/":                                     "open: the web interface, which shows the reason",
	"/healthz":                              "open: no organization",
	"/readyz":                               "open: no organization",
	"/install.sh":                           "open: no organization",
	"/.well-known/":                         "open: public metadata",
	"/.well-known/oauth-protected-resource": "open: public metadata",
	"/.well-known/oauth-protected-resource/mcp": "open: public metadata",
	"/oauth/":                         "open: each grant asks for an active organization (orgstate.RequireActive)",
	"GET /oauth/mcp-client":           "open: public metadata",
	"/api/oidc/":                      "open: sign-in",
	"/api/sso/":                       "open: sign-in",
	"/saml/":                          "open: public certificates; the sign-in needs OpenConsole, which is closed",
	"GET /api/terminal":               "closed",
	"GET /api/recordings/{file}":      "closed",
	"GET /api/sessions/{id}/live":     "closed",
	"GET /api/sessions/{id}/moderate": "closed",
	"GET /api/exports/{id}":           "closed",
	"GET /api/mcp-upstream/callback":  "closed",
	"GET /v1/ssh/{pool_id}":           "closed",
}

// TestBlockedDecidesEveryPath: every pattern that the server mounts has its decision, and
// every decision has a pattern.
func TestBlockedDecidesEveryPath(t *testing.T) {
	decidesEveryPath(t, blockedPaths, "whether a blocked organization serves the path")
	for pattern, d := range blockedPaths {
		why, open := strings.CutPrefix(d, "open: ")
		assert.True(t, d == "closed" || open && why != "", pattern)
	}
}

// openServices are about the person, another organization or the installation; the methods
// openMethods too, of other services. internal/orglife decides about each of their methods.
var (
	openServices = []string{"AuthService", "InstanceService", "LicenseService", "MFAChallengeService", "MFAService", "ProfileService", "SystemService"}
	openMethods  = []string{"MemberService/AcceptInvite", "OrganizationService/CreateOrganization", "SupportAccessService/RequestAccess", "SupportAccessService/EndAccess"}
)

// closedMethods are all other methods of werbot.v1 and those of the module of the server.
func closedMethods() (out []string) {
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(f protoreflect.FileDescriptor) bool {
		for i := range f.Services().Len() {
			s := f.Services().Get(i)
			for j := range s.Methods().Len() {
				method := string(s.Name()) + "/" + string(s.Methods().Get(j).Name())
				if !slices.Contains(openServices, string(s.Name())) && !slices.Contains(openMethods, method) {
					out = append(out, "/werbot.v1."+method)
				}
			}
		}
		return true
	})
	return append(out, "/werbot.ee.v1.CompatService/Get", "/werbot.ee.v1.CompatService/Set")
}

// TestBlockClosesReading: on a built server nobody of a blocked organization, no owner and
// no support, gets anything of it by a method or by a path, and nothing changes in it. They
// sign in, learn why, and can go to another organization of theirs. An instance admin whose
// own organization it is manages the installation. B is served all the time. Suspended the
// organization is read again, and active it is as before.
func TestBlockClosesReading(t *testing.T) {
	s := startSupportServer(t)
	c, recording := s.customer, "GET /api/recordings/"+s.customer.Session.String()+".cast"
	reads := []string{"/werbot.v1.TeamService/ListTeams", "/werbot.v1.AuditService/ListEvents", "/werbot.v1.OrgExportService/ListExports", "/werbot.v1.SettingsService/GetSettings"}
	inOther := clientIn(t, s.sys, s.other.ID, s.other.Owner)
	for _, r := range reads {
		s.ok(t, s.owner, r, "{}")
	}
	state := func(method, closeReading string) {
		t.Helper()
		s.ok(t, s.inB, "/werbot.v1.InstanceService/"+method, `{"orgId": "`+c.ID.String()+`"`+closeReading+`}`)
	}
	tenant := s.digest(t, s.other.ID)
	state("SuspendOrganization", `, "closeReading": true`)
	code, _ := s.ask(t, s.owner, reads[0], "{}")
	require.Equal(t, http.StatusUnauthorized, code, "the block signed everybody out")

	people := map[string]uuid.UUID{principal.RoleOwner: c.Owner, principal.RoleAdmin: c.Admin, principal.RoleMember: c.Member, "support": s.staff}
	clients := map[string]*http.Client{}
	for who, id := range people {
		clients[who] = clientIn(t, s.sys, c.ID, id)
	}
	s.exec(t, "UPDATE user_session SET mfa_at = now() WHERE org_id = $1", c.ID)
	methods := closedMethods()
	require.Greater(t, len(methods), 150)
	before := s.digest(t, c.ID)
	for who, hc := range clients {
		for _, m := range methods {
			code, body := s.ask(t, hc, m, "{}")
			assert.Equal(t, http.StatusBadRequest, code, "%s: %s", who, m)
			assert.Contains(t, body, "organization blocked: failed precondition", "%s: %s", who, m)
		}
		s.walkBlocked(t, who, hc)
		code, body := s.ask(t, hc, "GET /api/ee/compat/", "")
		assert.Equal(t, http.StatusForbidden, code, who)
		assert.Contains(t, body, "organization blocked", who)
		assert.Contains(t, s.ok(t, hc, "/werbot.v1.AuthService/GetSession", "{}"), `"organizationState":"blocked"`, "%s learns why", who)
		assert.NotContains(t, s.ok(t, hc, "/werbot.v1.SystemService/GetFeatures", "{}"), "planLimits", who)
		s.ok(t, hc, "/werbot.v1.ProfileService/GetProfile", "{}")
		s.ok(t, hc, "/werbot.v1.MFAService/ListFactors", "{}")
	}
	after := s.digest(t, c.ID)
	delete(before, "user_session") // last_seen_at
	delete(after, "user_session")
	assert.Equal(t, before, after)
	for _, r := range reads {
		s.ok(t, inOther, r, "{}")
	}
	assert.Equal(t, tenant, s.digest(t, s.other.ID))

	second := dbtest.Org(t, s.pool)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", second, c.Member)
	member := clients[principal.RoleMember]
	s.ok(t, member, "/werbot.v1.AuthService/SwitchOrganization", `{"orgId": "`+second.String()+`"}`)

	code, body := s.ask(t, clients[principal.RoleOwner], "/werbot.v1.InstanceService/ListOrganizations", "{}")
	require.NotEqual(t, http.StatusOK, code, "control: no instance admin: %s", body)
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", c.Owner)
	s.ok(t, clients[principal.RoleOwner], "/werbot.v1.InstanceService/ListOrganizations", "{}")

	state("SuspendOrganization", "")
	owner := clientIn(t, s.sys, c.ID, c.Owner)
	for _, r := range reads {
		s.ok(t, owner, r, "{}")
	}
	code, body = s.ask(t, owner, "/werbot.v1.TeamService/CreateTeam", `{"name": "ops"}`)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, body, "organization suspended")
	state("SuspendOrganization", `, "closeReading": true`)
	state("ResumeOrganization", "")
	owner = clientIn(t, s.sys, c.ID, c.Owner)
	s.ok(t, owner, "/werbot.v1.TeamService/CreateTeam", `{"name": "ops"}`)
	code, _ = s.ask(t, owner, recording, "")
	assert.NotContains(t, []int{http.StatusForbidden, http.StatusConflict}, code, "a recording without its file")
}

// walkBlocked asks every path of blockedPaths as who, a client in the blocked organization.
func (s *supportServer) walkBlocked(t *testing.T, who string, hc *http.Client) {
	t.Helper()
	for pattern, d := range blockedPaths {
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			method, path = http.MethodGet, pattern
		}
		path = strings.NewReplacer("{file}", s.customer.Session.String()+".cast", "{id}", s.customer.Export.String(), "{pool_id}", s.customer.Pool.String()).Replace(path)
		for _, method := range slices.Compact([]string{method, http.MethodHead}) {
			code, body := s.ask(t, hc, method+" "+path, "")
			if d != "closed" {
				assert.NotContains(t, body, "organization blocked", "%s: %s", who, pattern)
				continue
			}
			want := http.StatusForbidden
			if strings.HasPrefix(path, "/api/exports/") {
				want = http.StatusConflict
			}
			assert.Equal(t, want, code, "%s: %s %s: %s", who, method, pattern, body)
		}
	}
}
