package orglife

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

	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// gateDecisions says for each method of werbot.v1 where it is served:
//
//	reads    suspended, pending deletion (owner), frozen plan
//	export   the same, although it changes something
//	restore  pending deletion (owner)
//	support  suspended, frozen plan: an owner decides about support access
//	frozen   frozen plan: access, what only takes it away, and what the comments in
//	         procedures say
//	always   outside the gate, also during the purge and while blocked (blockedOpen)
//	closed   nowhere but in an active organization whose plan is not frozen;
//	         UpdateSettings: but for one setting (leave)
//
// A new method needs a line here. A name that starts with Get or List
// reads; one that starts so and changes something needs a decision in procedures.
const gateDecisions = `
reads AccessRequestService ListRequests GetRequest ListGrants
reads AccessService ListBindings
reads AgentProfileService ListAgentProfiles
reads AgentService ListAgents ListRuns GetRun ListProxyTools
reads AppService GetOIDCClient
reads ApprovalPolicyService ListApprovalPolicies
reads AuditService ListEvents GetEvent
reads AuditSinkService List ListSinkKinds
reads CAService ListCAs
reads CLISessionService ListCLISessions
reads GatewayService ListGateways ListJoinTokens
reads HostService ListHosts ListJoinTokens
reads IdentityProviderService ListIdentityProviders GetIdentityProvider
reads LockService ListLocks
reads MCPToolService ListPins
reads MCPUpstreamService ListConnections
reads MemberService ListMembers
reads OAuthConsentService GetAuthRequest
reads OrgExportService GetExport ListExports
reads OrgStorageService GetStorage
reads OrganizationService ListDomains
reads PolicyService GetResourceRules ListCommandRules ListClassRules ListCustomPolicies ListPathRules ListTerminalRules ListMFARules
reads ResourcePresetService ListResourcePresets
reads ResourceService ListResourceTypes ListResources ListAccessibleResources GetResource
reads SSHKeyService ListSSHKeys
reads SecretStoreService ListSecretStores ListSecretStoreKinds
reads SessionService ListSessions GetSession VerifyRecording
reads SettingsService GetSettings
reads SupportAccessService ListRequests GetRequest
reads TeamService ListTeams
reads UsageService GetUsage

export OrgExportService StartExport
restore OrganizationService RestoreOrganization
support SupportAccessService ApproveRequest DenyRequest RevokeAccess

frozen OrgStorageService DeleteStorage
frozen SecretStoreService GetWorkloadIdentity
frozen AppService OpenApp OpenAppToken OpenConsole GetSAMLIdP DeleteOIDCClient
frozen AccessRequestService CreateRequest Approve Deny Cancel RevokeGrant ReviewBreakGlass ExplainCommand
frozen AgentService EndRun ResumeRun RecordToolCall FinishToolCall ProposePlan
frozen CLISessionService RevokeCLISession
frozen CertService IssueUserCert
frozen LockService CreateLock DeleteLock
frozen MCPUpstreamService Connect Disconnect
frozen OAuthConsentService ApproveAppAuthRequest ApproveAuthRequest DenyAuthRequest LookupDeviceCode ApproveDeviceCode DenyDeviceCode
frozen SessionService TerminateSession ModerateSession
frozen MemberService RemoveMember
frozen AccessService DeleteBinding
frozen HostService RevokeHost RevokeJoinToken
frozen GatewayService RevokeJoinToken DeleteGatewayInstance DeleteAppsCert
frozen AgentProfileService RevokeAgentProfile
frozen SSHKeyService DeleteSSHKey
frozen MCPToolService ApprovePin BlockPin
frozen OrganizationService DeleteOrganization

always AuthService GetSetupState Setup StartLogin Login CompleteMFA Logout GetSession RequestPasswordReset ResetPassword ConfirmEmailChange
always AuthService BeginStepUp CompleteStepUp ListIdentityProviders LoginExternal ListMyOrganizations SwitchOrganization
always InstanceService ListOrganizations CreateOrganization SuspendOrganization ResumeOrganization DeleteOrganization
always InstanceService GetInstanceSettings UpdateInstanceSettings ListInstanceAudit DeleteUser ListInstanceAdmins RemoveInstanceAdmin
always LicenseService GetLicense SetLicense DeleteLicense
always MFAChallengeService GetChallenge ConfirmChallenge
always MFAService ListFactors EnrollTOTP ConfirmTOTP GenerateRecoveryCodes DeleteFactor BeginWebAuthnRegistration FinishWebAuthnRegistration
always MemberService AcceptInvite
always OrganizationService CreateOrganization
always ProfileService GetProfile UpdateProfile CancelEmailChange ChangePassword RequestAccountDeletion ConfirmAccountDeletion
always SupportAccessService RequestAccess EndAccess
always SystemService GetVersion ListCountries GetClientIP GetFeatures

closed AccessService CreateBinding
closed AgentProfileService CreateAgentProfile
closed AgentService CreateAgent UpdateAgent DeleteAgent
closed AppService SetOIDCClient RotateOIDCSecret RotateSAMLKey
closed ApprovalPolicyService CreateApprovalPolicy UpdateApprovalPolicy DeleteApprovalPolicy
closed AuditSinkService Create Update Delete Test Reset
closed CAService StartRotation FinishRotation
closed GatewayEnrollService Enroll
closed GatewayService CreateGateway UpdateGateway DeleteGateway CreateJoinToken SetAppsDomain
closed HostService Enroll BeginRenew Renew CreateJoinToken
closed IdentityProviderService CreateIdentityProvider UpdateIdentityProvider DeleteIdentityProvider
closed MemberService InviteMember UpdateMemberRole ReactivateMember
closed OrgStorageService SetStorage
closed OrganizationService AddDomain VerifyDomain DeleteDomain
closed PolicyService SetResourceRules CheckAccess TestCommand CreateCommandRule UpdateCommandRule DeleteCommandRule CreateClassRule DeleteClassRule
closed PolicyService CreateCustomPolicy UpdateCustomPolicy DeleteCustomPolicy CreatePathRule UpdatePathRule DeletePathRule
closed PolicyService CreateTerminalRule DeleteTerminalRule CreateMFARule UpdateMFARule DeleteMFARule
closed ResourcePresetService CreateResourcePreset UpdateResourcePreset DeleteResourcePreset
closed ResourceService CreateResource UpdateResource DeleteResource SetCredential ClearCredential ClearHostKey
closed SSHKeyService AddSSHKey UpdateSSHKey
closed SecretStoreService CreateSecretStore UpdateSecretStore DeleteSecretStore
closed SettingsService UpdateSettings
closed TeamService CreateTeam RenameTeam DeleteTeam AddTeamMember RemoveTeamMember
`

// decided is gateDecisions by procedure.
func decided(t *testing.T) map[string]served {
	t.Helper()
	classes := map[string]served{"reads": reading, "export": inSuspended | inPending | inFrozen, "restore": inPending, "support": inSuspended | inFrozen, "frozen": inFrozen, "always": always, "closed": 0}
	out := map[string]served{}
	for line := range strings.Lines(gateDecisions) {
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		where, ok := classes[words[0]]
		require.True(t, ok, line)
		for _, method := range words[2:] {
			procedure := "/werbot.v1." + words[1] + "/" + method
			require.NotContains(t, out, procedure)
			out[procedure] = where
		}
	}
	return out
}

// eePrefix is the start of the procedures of werbot-ee. This repository does not
// have their methods.
const eePrefix = "/werbot.ee.v1."

// withoutMethod are the core procedures of decisions that are not in seen.
func withoutMethod(decisions map[string]served, seen map[string]bool) (out []string) {
	for procedure := range decisions {
		if !seen[procedure] && !strings.HasPrefix(procedure, eePrefix) {
			out = append(out, procedure)
		}
	}
	return out
}

// TestGateClassifiesEveryProcedure: each method of werbot.v1 has its decision, and
// the gate follows it. A method that nobody decided about fails here, and the gate
// refuses it. werbot-ee has the same test for werbot.ee.v1; TestGateCloud has the
// entries of procedures for it.
func TestGateClassifiesEveryProcedure(t *testing.T) {
	want, seen := decided(t), map[string]bool{}
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				procedure := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(j).Name())
				seen[procedure] = true
				where, ok := want[procedure]
				if assert.True(t, ok, "%s is new: add it to gateDecisions, and to procedures unless it reads or stays closed", procedure) {
					assert.Equal(t, where, classify(http.MethodPost, procedure, nil), procedure)
				}
			}
		}
		return true
	})
	for procedure := range want {
		assert.True(t, seen[procedure], "%s has a decision but does not exist", procedure)
	}
	assert.Empty(t, withoutMethod(procedures, seen), "in procedures, but no methods")
	const gone, module = "/werbot.v1.AuthService/Gone", "/werbot.ee.v1.AuthService/Gone"
	assert.Equal(t, []string{gone}, withoutMethod(map[string]served{gone: always, module: always}, seen), "control")
	assert.Zero(t, classify(http.MethodPost, "/werbot.v1.OrgExportService/PurgeExports", nil), "a new change of a service that is open in part")
	assert.Zero(t, classify(http.MethodPost, "/werbot.v1.AuthService/NewChange", nil), "a new change of a service outside the gate")
}

// cloudOutside are all methods of werbot-ee that are outside the gate.
var cloudOutside = []string{
	"SignupService/GetSignupConfig", "SignupService/StartSignup", "SignupService/CompleteSignup",
	"CloudOperatorService/ListOrganizations", "CloudOperatorService/SetOrganizationPlan", "CloudOperatorService/UpdatePlan",
	"CloudOperatorService/ListAbuse", "CloudOperatorService/ResolveAbuse", "CloudOperatorService/ListGatewayVersions",
	"CloudOperatorService/GetCloudSettings", "CloudOperatorService/UpdateCloudSettings",
	"CloudOperatorService/GetBillingSettings", "CloudOperatorService/SetBillingSettings",
	"CloudOperatorService/SendPasswordLink",
}

// TestGateCloud: the sign-up and the operator of the cloud are served whatever the
// state of the caller's organization is, by their exact names. No other method of a
// module is, also not a new one of the same services. CloudService/OpenPortal has a
// line of its own, for the organization that has to pay.
func TestGateCloud(t *testing.T) {
	var entries []string
	for procedure := range procedures {
		if method, ok := strings.CutPrefix(procedure, eePrefix); ok {
			entries = append(entries, method)
		}
	}
	assert.ElementsMatch(t, append(slices.Clone(cloudOutside), "CloudService/OpenPortal"), entries, "a new entry needs its own decision")
	assert.Equal(t, inSuspended|inBlocked|inFrozen, classify(http.MethodPost, eePrefix+"CloudService/OpenPortal", nil))

	r := newGateRig()
	member := principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: principal.RoleMember, OrgState: orgstate.Suspended}
	for _, method := range cloudOutside {
		assert.Equal(t, always, classify(http.MethodPost, eePrefix+method, nil), method)
		_, refusal := r.ask(t, eePrefix+method, &member)
		assert.Empty(t, refusal, method)
	}
	for _, method := range []string{
		"CloudOperatorService/Other", "CloudOperatorService/UpdatePlans", "CloudOperatorService/UpdatePlan/", "CloudOperatorService/",
		"SignupService/Other", "SignupService/StartSignup2", "CloudService/UpdatePlan", "OtherService/StartSignup",
	} {
		assert.Equal(t, inFrozen, classify(http.MethodPost, eePrefix+method, nil), method)
		assert.Zero(t, classify(http.MethodPost, eePrefix+method, map[string]bool{eePrefix + method: true}), method)
		_, refusal := r.ask(t, eePrefix+method, &member)
		assert.Contains(t, refusal, "organization suspended", method)
	}
	assert.Equal(t, reading|inFrozen, classify(http.MethodPost, eePrefix+"CloudService/GetPlan", nil), "a member reads the plan by its name")
	assert.Zero(t, classify(http.MethodPost, "/werbot.v1.CloudOperatorService/UpdatePlan", nil), "of the core")
}

// TestGateOpenPortalInSuspended: the portal of the payments is open to a suspended
// and a blocked organization and in a frozen plan, but not during the deletion. A checkout
// and a change of the plan need an active organization.
func TestGateOpenPortalInSuspended(t *testing.T) {
	const portal, checkout, change = eePrefix + "CloudService/OpenPortal",
		eePrefix + "CloudService/StartCheckout", eePrefix + "CloudService/ChangePlan"
	r := newGateRig()
	owner := func(org uuid.UUID, state string) *principal.Principal {
		return &principal.Principal{UserID: uuid.New(), OrgID: org, Role: principal.RoleOwner, OrgState: state}
	}
	for _, tc := range []struct {
		name                     string
		p                        *principal.Principal
		portal, checkout, change string // the refusal, "" = served
	}{
		{name: "active", p: owner(r.b, orgstate.Active)},
		{name: "active, frozen plan", p: owner(r.a, orgstate.Active)},
		{name: "suspended", p: owner(r.b, orgstate.Suspended), checkout: refusedSuspended, change: refusedSuspended},
		{name: "blocked", p: owner(r.b, orgstate.Blocked), checkout: refusedBlocked, change: refusedBlocked},
		{name: "pending deletion", p: owner(r.b, orgstate.PendingDeletion), portal: refusedPending, checkout: refusedPending, change: refusedPending},
	} {
		for procedure, want := range map[string]string{portal: tc.portal, checkout: tc.checkout, change: tc.change} {
			_, refusal := r.ask(t, procedure, tc.p)
			if want == "" {
				assert.Empty(t, refusal, "%s: %s", tc.name, procedure)
			} else {
				assert.Contains(t, refusal, want, "%s: %s", tc.name, procedure)
			}
		}
	}
}
