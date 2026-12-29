package orglife

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

const refusedFrozen = "organization frozen: failed precondition"

// gateRig is a gate in front of a handler that counts what reaches it. The plan
// of the organization a is frozen, the one of b is not.
type gateRig struct {
	handler http.Handler
	a, b    uuid.UUID
	served  int
	known   bool        // the last request that was served has its principal
	asked   []uuid.UUID // whose plan the gate asked for
	log     *syncLog
}

func newGateRig() *gateRig {
	r := &gateRig{a: uuid.New(), b: uuid.New(), log: &syncLog{}}
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.served++
		_, r.known = principal.From(req.Context())
		w.WriteHeader(http.StatusOK)
	})
	r.handler = Gate(next, map[string]bool{"/werbot.ee.v1.ChainService/SetChain": true}, func(_ context.Context, org uuid.UUID) bool {
		r.asked = append(r.asked, org)
		return org == r.a
	}, slog.New(slog.NewTextHandler(r.log, nil)))
	return r
}

// ask sends request ("<method> <path>", POST without a method) as p and returns
// "" when the handler served it, else the text of the refusal.
func (r *gateRig) ask(t *testing.T, request string, p *principal.Principal) (status int, refusal string) {
	t.Helper()
	method, path, ok := strings.Cut(request, " ")
	if !ok {
		method, path = http.MethodPost, request
	}
	asks := method == "UPGRADE"
	if asks {
		method = http.MethodGet
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if asks {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}
	if p != nil {
		req = req.WithContext(principal.With(req.Context(), *p))
	}
	before, res := r.served, httptest.NewRecorder()
	r.handler.ServeHTTP(res, req)
	if r.served > before {
		return res.Code, ""
	}
	if !strings.HasPrefix(path, connectPrefix) {
		return res.Code, strings.TrimSpace(res.Body.String())
	}
	var body struct {
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body), res.Body.String())
	require.NotEmpty(t, body.Message, request)
	return res.Code, body.Message
}

const (
	readCore      = "/werbot.v1.TeamService/ListTeams"
	changeCore    = "/werbot.v1.TeamService/CreateTeam"
	verifyDomain  = "/werbot.v1.OrganizationService/VerifyDomain"
	startExport   = "/werbot.v1.OrgExportService/StartExport"
	restoreOrg    = "/werbot.v1.OrganizationService/RestoreOrganization"
	deleteStorage = "/werbot.v1.OrgStorageService/DeleteStorage"
	removeMember  = "/werbot.v1.MemberService/RemoveMember"
	leaveTeam     = "/werbot.v1.TeamService/RemoveTeamMember"
	approvePin    = "/werbot.v1.MCPToolService/ApprovePin"
	deleteOrg     = "/werbot.v1.OrganizationService/DeleteOrganization"
	issueCert     = "/werbot.v1.CertService/IssueUserCert"
	stepUp        = "/werbot.v1.AuthService/BeginStepUp"
	readModule    = "/werbot.ee.v1.ChainService/GetChain"
	changeModule  = "/werbot.ee.v1.ChainService/SetChain"
	narrowModule  = "/werbot.ee.v1.ChainService/DeleteChain"
	searchModule  = "/werbot.ee.v1.AIService/SearchAudit"
	recording     = "GET /api/recordings/1.cast"
	download      = "GET /api/exports/1"
	terminal      = "GET /api/terminal"
	modulePath    = "GET /api/ee/reports/runs/1"
	upgrade       = "UPGRADE /api/terminal" // a GET that asks for a WebSocket
)

// gateRequests are one request of each kind the gate tells apart.
var gateRequests = []string{
	readCore, "/werbot.v1.OrgExportService/GetExport", "/werbot.v1.SessionService/VerifyRecording", changeCore, verifyDomain, startExport,
	restoreOrg, deleteStorage, removeMember, leaveTeam, approvePin, deleteOrg, issueCert, "/werbot.v1.AgentService/ResumeRun", "/werbot.v1.AccessRequestService/Approve",
	readModule, searchModule, changeModule, narrowModule, "GET " + changeCore + "?connect=v1",
	recording, "HEAD /api/recordings/1.cast", "POST /api/recordings/1.cast", download, "HEAD /api/exports/1", "DELETE /api/exports/1",
	terminal, upgrade, "GET /api/sessions/1/live", "GET /api/sessions/1/moderate", "GET /api/mcp-upstream/callback", modulePath, "GET /v1/ssh/1",
	stepUp, "/werbot.v1.MFAChallengeService/ConfirmChallenge", "/werbot.v1.MFAService/EnrollTOTP", "/werbot.v1.AuthService/SwitchOrganization",
	"/werbot.v1.ProfileService/UpdateProfile", "/werbot.v1.InstanceService/ResumeOrganization", "/werbot.v1.LicenseService/SetLicense",
	"/werbot.v1.SystemService/GetFeatures", "/werbot.v1.OrganizationService/CreateOrganization", "/werbot.v1.MemberService/AcceptInvite",
	"GET /api/oidc/1/start", "GET /api/sso/ldap/1/start", "GET /", "GET /healthz", "GET /oauth/authorize",
}

// TestGateStates: what each state lets through, for an owner and for others.
// Everything else gets the answer of the state, and nothing reaches its handler.
// The active organization B is served all the same requests.
func TestGateStates(t *testing.T) {
	outside := gateRequests[slices.Index(gateRequests, stepUp):] // sign-in, second factor, installation, web interface
	reads := append([]string{readCore, "/werbot.v1.OrgExportService/GetExport", "/werbot.v1.SessionService/VerifyRecording",
		readModule, recording, "HEAD /api/recordings/1.cast", download, "HEAD /api/exports/1"}, outside...)
	for _, c := range []struct {
		name, state, role string
		frozen            bool // the plan
		served            []string
		refusal           string
	}{
		{"active", orgstate.Active, principal.RoleMember, false, gateRequests, ""},
		{"suspended", orgstate.Suspended, principal.RoleMember, false, append([]string{startExport}, reads...), refusedSuspended},
		{"suspended, owner, frozen plan", orgstate.Suspended, principal.RoleOwner, true, append([]string{startExport}, reads...), refusedSuspended},
		{"blocked, owner", orgstate.Blocked, principal.RoleOwner, false, outside, refusedBlocked},
		{"blocked, member, frozen plan", orgstate.Blocked, principal.RoleMember, true, outside, refusedBlocked},
		{"pending deletion, owner", orgstate.PendingDeletion, principal.RoleOwner, false, append([]string{startExport, restoreOrg}, reads...), refusedPending},
		{"pending deletion, admin", orgstate.PendingDeletion, principal.RoleAdmin, false, outside, refusedPending},
		{"purge, owner", principal.OrgPurging, principal.RoleOwner, false, outside, refusedPurging},
		{"frozen plan", orgstate.Active, principal.RoleOwner, true, append([]string{startExport, deleteStorage, removeMember, approvePin, deleteOrg, issueCert,
			"/werbot.v1.AgentService/ResumeRun", "/werbot.v1.AccessRequestService/Approve", searchModule, narrowModule,
			"POST /api/recordings/1.cast", "DELETE /api/exports/1", terminal, upgrade, "GET /api/sessions/1/live", "GET /api/sessions/1/moderate",
			"GET /api/mcp-upstream/callback", modulePath, "GET /v1/ssh/1"}, reads...), refusedFrozen},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newGateRig()
			org := r.b
			if c.frozen {
				org = r.a
			}
			p := &principal.Principal{UserID: uuid.New(), OrgID: org, Role: c.role, OrgState: c.state}
			neighbor := &principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: principal.RoleMember, OrgState: orgstate.Active}
			var served []string
			for _, request := range gateRequests {
				status, refusal := r.ask(t, request, neighbor)
				require.Empty(t, refusal, "control: %s of B", request)
				require.Equal(t, http.StatusOK, status, request)
				if status, refusal = r.ask(t, request, p); refusal == "" {
					served = append(served, request)
					continue
				}
				assert.Equal(t, c.refusal, refusal, request)
				want := http.StatusForbidden
				if strings.Contains(request, connectPrefix) {
					want = http.StatusBadRequest
				}
				if strings.Contains(request, exportsPath) {
					want = http.StatusConflict
				}
				assert.Equal(t, want, status, request)
			}
			assert.ElementsMatch(t, c.served, served)
			assert.Empty(t, r.log.String())
		})
	}
}

// TestGateUnknownState: a principal whose organization or its state is not known
// is refused; a request without a principal passes to its handler.
func TestGateUnknownState(t *testing.T) {
	r := newGateRig()
	good := principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: principal.RoleOwner, OrgState: orgstate.Active}
	noState, newState, noOrg := good, good, good
	noState.OrgState, newState.OrgState, noOrg.OrgID = "", "archived", uuid.Nil
	for _, request := range []string{readCore, changeCore, readModule, terminal, download, modulePath} {
		_, refusal := r.ask(t, request, &good)
		require.Empty(t, refusal, "control: %s", request)
		_, refusal = r.ask(t, request, nil)
		assert.Empty(t, refusal, "%s without a principal", request)
		for name, p := range map[string]principal.Principal{"no state": noState, "unknown state": newState, "no organization": noOrg} {
			status, refusal := r.ask(t, request, &p)
			assert.Equal(t, http.StatusServiceUnavailable, status, "%s: %s", name, request)
			assert.Equal(t, "unavailable", refusal, "%s: %s", name, request)
		}
	}
	assert.Contains(t, r.log.String(), `unknown state \"archived\"`)
	_, refusal := r.ask(t, stepUp, &noState)
	assert.Empty(t, refusal, "a way to another organization stays open")
}

// TestGateAsksPlanLate: the plan is asked for only when a frozen one would close
// the request, and only of an active organization.
func TestGateAsksPlanLate(t *testing.T) {
	r := newGateRig()
	p := principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: principal.RoleOwner, OrgState: orgstate.Active}
	for _, request := range []string{readCore, readModule, narrowModule, removeMember, approvePin, deleteOrg, issueCert, terminal, startExport, stepUp, "GET /"} {
		r.ask(t, request, &p)
	}
	suspended := p
	suspended.OrgState = orgstate.Suspended
	r.ask(t, changeCore, &suspended)
	assert.Empty(t, r.asked)
	r.ask(t, changeCore, &p)
	r.ask(t, changeModule, &p)
	assert.Equal(t, []uuid.UUID{r.b, r.b}, r.asked, "control")
}

// TestGateAnswers: each protocol gets the refusal in its own form.
func TestGateAnswers(t *testing.T) {
	r := newGateRig()
	p := principal.Principal{UserID: uuid.New(), OrgID: r.a, Role: principal.RoleOwner, OrgState: orgstate.Suspended}
	for _, c := range []struct {
		path, contentType string
		status            int
		header, body      string // expected grpc-status and grpc-message, and the body
	}{
		{changeCore, "application/json", http.StatusBadRequest, "", `{"code":"failed_precondition","message":"` + refusedSuspended + `"}`},
		{changeModule, "application/proto", http.StatusBadRequest, "", `{"code":"failed_precondition","message":"` + refusedSuspended + `"}`},
		{changeCore, "application/grpc-web+proto", http.StatusOK, "9 " + refusedSuspended, ""},
		{changeCore, "application/grpc+proto", http.StatusOK, "9 " + refusedSuspended, ""},
		{"/api/terminal", "", http.StatusForbidden, "", refusedSuspended + "\n"},
		{"/v1/ssh/1", "", http.StatusForbidden, "", refusedSuspended + "\n"},
	} {
		req := httptest.NewRequestWithContext(principal.With(t.Context(), p), http.MethodPost, c.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", c.contentType)
		res := httptest.NewRecorder()
		r.handler.ServeHTTP(res, req)
		name := c.path + " " + c.contentType
		assert.Equal(t, c.status, res.Code, name)
		assert.Equal(t, c.body, res.Body.String(), name)
		h := res.Result().Header
		status, message := cmp.Or(h.Get("Grpc-Status"), res.Result().Trailer.Get("Grpc-Status")), cmp.Or(h.Get("Grpc-Message"), res.Result().Trailer.Get("Grpc-Message"))
		assert.Equal(t, c.header, strings.TrimSpace(status+" "+message), name)
	}
	assert.Zero(t, r.served)
}
