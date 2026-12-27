package orglife

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// endingProcedures end an access that a gateway may be serving.
var endingProcedures = []string{
	werbotv1connect.SessionServiceTerminateSessionProcedure,
	werbotv1connect.SessionServiceModerateSessionProcedure,
	werbotv1connect.AccessRequestServiceRevokeGrantProcedure,
	werbotv1connect.AccessServiceDeleteBindingProcedure,
	werbotv1connect.LockServiceCreateLockProcedure,
	werbotv1connect.MemberServiceRemoveMemberProcedure,
	werbotv1connect.MemberServiceUpdateMemberRoleProcedure,
	werbotv1connect.TeamServiceDeleteTeamProcedure,
	werbotv1connect.TeamServiceRemoveTeamMemberProcedure,
	werbotv1connect.ResourceServiceUpdateResourceProcedure,
	werbotv1connect.ResourceServiceDeleteResourceProcedure,
	werbotv1connect.PolicyServiceSetResourceRulesProcedure,
	werbotv1connect.PolicyServiceCreateCommandRuleProcedure,
	werbotv1connect.PolicyServiceUpdateCommandRuleProcedure,
	werbotv1connect.PolicyServiceDeleteCommandRuleProcedure,
	werbotv1connect.PolicyServiceCreateClassRuleProcedure,
	werbotv1connect.PolicyServiceDeleteClassRuleProcedure,
	werbotv1connect.PolicyServiceCreatePathRuleProcedure,
	werbotv1connect.PolicyServiceUpdatePathRuleProcedure,
	werbotv1connect.PolicyServiceDeletePathRuleProcedure,
	werbotv1connect.PolicyServiceCreateTerminalRuleProcedure,
	werbotv1connect.PolicyServiceDeleteTerminalRuleProcedure,
	werbotv1connect.PolicyServiceCreateMFARuleProcedure,
	werbotv1connect.PolicyServiceUpdateMFARuleProcedure,
	werbotv1connect.PolicyServiceDeleteMFARuleProcedure,
	werbotv1connect.PolicyServiceCreateCustomPolicyProcedure,
	werbotv1connect.PolicyServiceUpdateCustomPolicyProcedure,
	werbotv1connect.PolicyServiceDeleteCustomPolicyProcedure,
	werbotv1connect.MCPToolServiceBlockPinProcedure,
	werbotv1connect.AgentServiceUpdateAgentProcedure,
	werbotv1connect.AgentServiceDeleteAgentProcedure,
	werbotv1connect.AgentServiceEndRunProcedure,
	werbotv1connect.AgentProfileServiceRevokeAgentProfileProcedure,
	werbotv1connect.GatewayServiceDeleteGatewayProcedure,
	werbotv1connect.GatewayServiceDeleteGatewayInstanceProcedure,
	werbotv1connect.SettingsServiceUpdateSettingsProcedure,
	werbotv1connect.InstanceServiceSuspendOrganizationProcedure,
	werbotv1connect.InstanceServiceDeleteOrganizationProcedure,
	werbotv1connect.InstanceServiceDeleteUserProcedure,
	werbotv1connect.InstanceServiceRemoveInstanceAdminProcedure,
	werbotv1connect.OrganizationServiceDeleteOrganizationProcedure,
	werbotv1connect.SupportAccessServiceRevokeAccessProcedure,
	werbotv1connect.SupportAccessServiceEndAccessProcedure,
	// the own account, with everything that is open under it
	werbotv1connect.ProfileServiceConfirmAccountDeletionProcedure,
	// the agent runs of the person, and with a reset the support access
	werbotv1connect.ProfileServiceChangePasswordProcedure,
	werbotv1connect.AuthServiceResetPasswordProcedure,
	werbotv1connect.AuthServiceConfirmEmailChangeProcedure,
	werbotv1connect.SSHKeyServiceDeleteSSHKeyProcedure,
	werbotv1connect.AppServiceDeleteOIDCClientProcedure,
	werbotv1connect.GatewayServiceDeleteAppsCertProcedure,
	eePrefix + "AccessReviewService/DecideItem",
	eePrefix + "AccessReviewService/SignOff",
	eePrefix + "ModerationService/CreateRule",
}

// silentProcedures are all methods of werbot.v1 that MayEndAccess leaves out though
// their names do not say that they read. A new one needs a look: does it end an access?
const silentProcedures = `
SessionService VerifyRecording
OrgExportService StartExport
AccessRequestService ExplainCommand
AuditSinkService Test
OAuthConsentService LookupDeviceCode
PolicyService CheckAccess TestCommand
AppService OpenApp OpenAppToken OpenConsole
OAuthConsentService ApproveAppAuthRequest
AuthService Setup StartLogin Login CompleteMFA Logout RequestPasswordReset
AuthService BeginStepUp CompleteStepUp LoginExternal SwitchOrganization
LicenseService SetLicense DeleteLicense
MFAChallengeService ConfirmChallenge
MFAService EnrollTOTP ConfirmTOTP GenerateRecoveryCodes DeleteFactor BeginWebAuthnRegistration FinishWebAuthnRegistration
MemberService AcceptInvite
OrganizationService CreateOrganization
ProfileService UpdateProfile CancelEmailChange RequestAccountDeletion
SupportAccessService RequestAccess
`

// TestMayEndAccess: the rule has every method that ends an access, whatever class the
// gate gives it, and no method that reads.
func TestMayEndAccess(t *testing.T) {
	for _, procedure := range endingProcedures {
		assert.True(t, MayEndAccess(procedure), procedure)
	}
	for _, path := range []string{
		werbotv1connect.LockServiceListLocksProcedure, werbotv1connect.SystemServiceGetFeaturesProcedure,
		werbotv1connect.InstanceServiceListOrganizationsProcedure, werbotv1connect.SecretStoreServiceGetWorkloadIdentityProcedure,
		eePrefix + "AccessReviewService/ListItems", eePrefix + "PolicySimulationService/WhoCanAccess", eePrefix + "CloudOperatorService/ListAbuse",
		"/", "/api/recordings/x", "/api/scim/v2/Users/x", "/healthz",
	} {
		assert.False(t, MayEndAccess(path), path)
	}
	assert.True(t, MayEndAccess("/werbot.v1.AccessService/NewChange"), "a new method is in by itself")
	assert.True(t, MayEndAccess(eePrefix+"AccessReviewService/NewChange"))
	assert.True(t, MayEndAccess("/werbot.v1.InstanceService/NewChange"))
}

// TestMayEndAccessLeavesOut: exactly the methods of silentProcedures and those that read
// by their names are left out.
func TestMayEndAccessLeavesOut(t *testing.T) {
	var want, got []string
	for line := range strings.Lines(silentProcedures) {
		if words := strings.Fields(line); len(words) > 0 {
			for _, method := range words[1:] {
				want = append(want, "/werbot.v1."+words[0]+"/"+method)
			}
		}
	}
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				procedure := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(j).Name())
				if !readsByName(procedure) && !MayEndAccess(procedure) {
					got = append(got, procedure)
				}
			}
		}
		return true
	})
	assert.ElementsMatch(t, want, got)
}
