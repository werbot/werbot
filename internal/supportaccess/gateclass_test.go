package supportaccess

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// supportDecisions says for each method of werbot.v1 what support may do:
//
//	open    as every member with the same role
//	test    the same, a connection test: a limit, an event first, only a status back
//	own     only what belongs to the person
//	field   as open; internal/access refuses break_glass
//	closed  nothing
//
// A new method needs a line here, and one in procedures unless it stays closed. Closed
// is right for what changes where stored credentials go or how that place is checked,
// what gives a right that outlives the access, what takes data out, and what decides
// for the customer.
const supportDecisions = `
open AccessRequestService ListRequests GetRequest ListGrants
open AccessService ListBindings
open AgentProfileService ListAgentProfiles
open AgentService ListAgents ListRuns GetRun
open AppService GetOIDCClient
open ApprovalPolicyService ListApprovalPolicies
open AuditService ListEvents GetEvent
open AuditSinkService List ListSinkKinds
open AuthService GetSetupState Setup StartLogin Login CompleteMFA RequestPasswordReset ResetPassword
open AuthService ConfirmEmailChange ListIdentityProviders LoginExternal
open CAService ListCAs
open CLISessionService ListCLISessions
open GatewayService ListGateways ListJoinTokens
open HostService ListHosts ListJoinTokens
open IdentityProviderService ListIdentityProviders GetIdentityProvider
open LockService ListLocks
open MCPToolService ListPins
open MemberService ListMembers
open OAuthConsentService GetAuthRequest DenyAuthRequest LookupDeviceCode DenyDeviceCode
open OrganizationService ListDomains
open PolicyService GetResourceRules ListCommandRules ListClassRules ListCustomPolicies ListPathRules ListTerminalRules ListMFARules
open PolicyService CheckAccess TestCommand
open ResourcePresetService ListResourcePresets
open ResourceService ListResourceTypes ListAccessibleResources ListResources GetResource
open SecretStoreService ListSecretStores ListSecretStoreKinds
open SessionService ListSessions GetSession VerifyRecording
open SettingsService GetSettings
open SupportAccessService ListRequests GetRequest
open SystemService GetVersion ListCountries GetClientIP GetFeatures
open TeamService ListTeams
open UsageService GetUsage

test AuditSinkService Test

own AccessRequestService Cancel RevokeGrant
own AuthService Logout GetSession BeginStepUp CompleteStepUp ListMyOrganizations SwitchOrganization
own MCPUpstreamService ListConnections
own MFAChallengeService GetChallenge ConfirmChallenge
own MFAService ListFactors
own ProfileService GetProfile
own SSHKeyService ListSSHKeys
own SessionService TerminateSession
own SupportAccessService EndAccess

field AccessRequestService CreateRequest

closed AccessRequestService Approve Deny ReviewBreakGlass ExplainCommand
closed AccessService CreateBinding DeleteBinding
closed AgentProfileService CreateAgentProfile RevokeAgentProfile
closed AgentService CreateAgent UpdateAgent DeleteAgent EndRun ResumeRun RecordToolCall FinishToolCall
closed AgentService ProposePlan ListProxyTools
closed AppService OpenApp OpenAppToken OpenConsole SetOIDCClient RotateOIDCSecret DeleteOIDCClient GetSAMLIdP RotateSAMLKey
closed ApprovalPolicyService CreateApprovalPolicy UpdateApprovalPolicy DeleteApprovalPolicy
closed AuditSinkService Create Update Delete Reset
closed CAService StartRotation FinishRotation
closed CLISessionService RevokeCLISession
closed CertService IssueUserCert
closed GatewayEnrollService Enroll
closed GatewayService CreateGateway DeleteGateway DeleteGatewayInstance UpdateGateway CreateJoinToken RevokeJoinToken SetAppsDomain DeleteAppsCert
closed HostService Enroll BeginRenew Renew RevokeHost CreateJoinToken RevokeJoinToken
closed IdentityProviderService CreateIdentityProvider UpdateIdentityProvider DeleteIdentityProvider
closed InstanceService ListOrganizations CreateOrganization SuspendOrganization ResumeOrganization DeleteOrganization GetInstanceSettings UpdateInstanceSettings
closed InstanceService ListInstanceAudit DeleteUser ListInstanceAdmins RemoveInstanceAdmin
closed LicenseService GetLicense SetLicense DeleteLicense
closed LockService CreateLock DeleteLock
closed MCPToolService ApprovePin BlockPin
closed MCPUpstreamService Connect Disconnect
closed MFAService EnrollTOTP ConfirmTOTP GenerateRecoveryCodes DeleteFactor BeginWebAuthnRegistration FinishWebAuthnRegistration
closed MemberService InviteMember AcceptInvite UpdateMemberRole RemoveMember ReactivateMember
closed OAuthConsentService ApproveAuthRequest ApproveDeviceCode ApproveAppAuthRequest
closed OrgExportService StartExport GetExport ListExports
closed OrgStorageService GetStorage SetStorage DeleteStorage
closed OrganizationService AddDomain VerifyDomain DeleteDomain DeleteOrganization RestoreOrganization CreateOrganization
closed PolicyService SetResourceRules CreateCommandRule UpdateCommandRule DeleteCommandRule CreateClassRule DeleteClassRule CreateCustomPolicy
closed PolicyService UpdateCustomPolicy DeleteCustomPolicy CreatePathRule UpdatePathRule DeletePathRule CreateTerminalRule DeleteTerminalRule
closed PolicyService CreateMFARule UpdateMFARule DeleteMFARule
closed ProfileService UpdateProfile CancelEmailChange ChangePassword RequestAccountDeletion ConfirmAccountDeletion
closed ResourcePresetService CreateResourcePreset UpdateResourcePreset DeleteResourcePreset
closed ResourceService UpdateResource CreateResource DeleteResource SetCredential ClearCredential ClearHostKey
closed SSHKeyService AddSSHKey UpdateSSHKey DeleteSSHKey
closed SecretStoreService CreateSecretStore UpdateSecretStore DeleteSecretStore GetWorkloadIdentity
closed SessionService ModerateSession
closed SettingsService UpdateSettings
closed SupportAccessService RequestAccess ApproveRequest DenyRequest RevokeAccess
closed TeamService CreateTeam RenameTeam DeleteTeam AddTeamMember RemoveTeamMember
`

// decided is supportDecisions by procedure.
func decided(t *testing.T) (byProcedure map[string]decision, lines map[string]int) {
	t.Helper()
	classes := map[string]decision{"open": opened, "test": tested, "own": own, "field": opened, "closed": closed}
	byProcedure, lines = map[string]decision{}, map[string]int{}
	for line := range strings.Lines(supportDecisions) {
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		d, ok := classes[words[0]]
		require.True(t, ok, line)
		lines[words[0]] += len(words) - 2
		for _, method := range words[2:] {
			procedure := "/werbot.v1." + words[1] + "/" + method
			require.NotContains(t, byProcedure, procedure)
			byProcedure[procedure] = d
		}
	}
	return byProcedure, lines
}

func post(path string) *http.Request { return httptest.NewRequest(http.MethodPost, path, nil) }

// TestSupportDecidesEveryProcedure: each method of werbot.v1 has its decision, and the
// gate follows it. A method that nobody decided about fails here, and the gate refuses it.
func TestSupportDecidesEveryProcedure(t *testing.T) {
	want, lines := decided(t)
	assert.Equal(t, map[string]int{"open": 68, "test": 1, "own": 16, "field": 1, "closed": 149}, lines,
		"a changed count changes what docs/support-access.md promises")
	seen := map[string]bool{}
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				procedure := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(j).Name())
				seen[procedure] = true
				d, ok := want[procedure]
				if assert.True(t, ok, "%s is new: add it to supportDecisions, and to procedures unless it stays closed", procedure) {
					assert.Equal(t, d, classify(http.NewServeMux(), nil, post(procedure)), procedure)
				}
			}
		}
		return true
	})
	for procedure := range want {
		assert.True(t, seen[procedure], "%s has a decision but does not exist", procedure)
	}
	for procedure := range procedures {
		assert.True(t, seen[procedure], "%s is in procedures but does not exist", procedure)
	}
}

// TestSupportModuleClassify: a method of a module is open only with the option support,
// and a connection test stays one with it.
func TestSupportModuleClassify(t *testing.T) {
	const list, set = "/werbot.ee.v1.ChainService/ListChains", "/werbot.ee.v1.ChainService/SetChain"
	mux, open := http.NewServeMux(), map[string]bool{list: true}
	for _, test := range []string{"EnterpriseIdPService/TestConnection", "ITSMService/TestConnection", "KeyStoreService/Test", "SSFService/VerifyStream"} {
		procedure := "/werbot.ee.v1." + test
		assert.Equal(t, closed, classify(mux, open, post(procedure)), procedure)
		open[procedure] = true
		assert.Equal(t, tested, classify(mux, open, post(procedure)), procedure)
	}
	assert.Equal(t, opened, classify(mux, open, post(list)))
	assert.Equal(t, closed, classify(mux, open, post(set)))
	assert.Equal(t, closed, classify(mux, nil, post(list)))
}

// TestSupportOpenPaths: these paths and no others are not closed. A new one is a decision.
func TestSupportOpenPaths(t *testing.T) {
	by := map[decision][]string{}
	for _, pattern := range slices.Sorted(maps.Keys(paths)) {
		by[paths[pattern]] = append(by[paths[pattern]], pattern)
	}
	assert.Equal(t, map[decision][]string{
		opened: {"/", "/.well-known/", "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp",
			"/api/ee/sso/saml/", "/api/oidc/", "/api/sso/", "/healthz", "/install.sh", "/oauth/", "/readyz", "/saml/", "GET /oauth/mcp-client"},
		own:      {"GET /api/terminal"},
		recorded: {"GET /api/recordings/{file}"},
		watched:  {"GET /api/sessions/{id}/live"},
	}, by)
}

// TestSupportTestHasOneField: a request with a second field is no connection test, also
// when only the first is set, and a field that is no id takes no address either.
func TestSupportTestHasOneField(t *testing.T) {
	ask := func(procedure, body string) error {
		r := httptest.NewRequest(http.MethodPost, procedure, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		_, err := readTest(r)
		return err
	}
	const id = "0197f6a2-9f4e-7c3f-8d53-2b8f0f1b8a11"
	require.NoError(t, ask("/werbot.v1.AuditSinkService/Test", `{"id": "`+id+`"}`))
	require.ErrorIs(t, ask("/werbot.v1.MemberService/UpdateMemberRole", `{"userId": "`+id+`"}`), errRefused)
	const named = "/werbot.v1.OAuthConsentService/LookupDeviceCode" // one field, not named id, as in the tests of modules
	require.NoError(t, ask(named, `{"userCode": "aws_kms"}`))
	require.ErrorIs(t, ask(named, `{"userCode": "https://a.example.test"}`), errRefused)
}

// TestSupportTestNamesNoAddress: a connection test of the core has one field, and it
// names what is stored.
func TestSupportTestNamesNoAddress(t *testing.T) {
	fields := (&werbotv1.AuditSinkServiceTestRequest{}).ProtoReflect().Descriptor().Fields()
	require.Equal(t, 1, fields.Len())
	assert.Equal(t, protoreflect.StringKind, fields.Get(0).Kind())
	assert.Equal(t, protoreflect.Name("id"), fields.Get(0).Name())
	for _, object := range []string{"", "https://werbot.example.test", "10.0.0.1:22", "a b", "a.example.test", strings.Repeat("a", 65)} {
		assert.False(t, testObject.MatchString(object), object)
	}
	for _, object := range []string{"0197f6a2-9f4e-7c3f-8d53-2b8f0f1b8a11", "jira", "aws_kms"} {
		assert.True(t, testObject.MatchString(object), object)
	}
}
