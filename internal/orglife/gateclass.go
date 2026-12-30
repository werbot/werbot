package orglife

import (
	"net/http"
	"strings"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// served says where a request is served although its organization is not active
// or its plan is frozen.
type served uint8

const (
	inSuspended served = 1 << iota
	inPending          // to an owner
	inFrozen
	inBlocked // to an owner; reading is not
	always    // outside the gate: in every state, to every member, also during the purge

	reading = inSuspended | inPending | inFrozen
)

// procedures has the core procedures that are served elsewhere than their name
// says (readsByName), and all that are outside the gate, those of modules too. A
// procedure of the core that changes something and is missing here works only in an
// active organization whose plan is not frozen. TestGateClassifiesEveryProcedure asks
// for a decision about a new one.
var procedures = map[string]served{
	werbotv1connect.SessionServiceVerifyRecordingProcedure: reading,

	// The owner takes the data along until the purge begins. In a suspended
	// organization this, the decisions about support and the setting of its emergency
	// access (leave) are the only changes.
	werbotv1connect.OrgExportServiceStartExportProcedure:            inSuspended | inPending | inFrozen,
	werbotv1connect.OrganizationServiceRestoreOrganizationProcedure: inPending,
	// An owner lets support help, or not, whatever is wrong with the plan. The
	// deletion of the organization ends the access itself.
	werbotv1connect.SupportAccessServiceApproveRequestProcedure: inSuspended | inFrozen,
	werbotv1connect.SupportAccessServiceDenyRequestProcedure:    inSuspended | inFrozen,
	werbotv1connect.SupportAccessServiceRevokeAccessProcedure:   inSuspended | inFrozen,
	// The portal of the payments, of werbot-ee: a suspended organization goes there to
	// pay, and a blocked one, which still pays, to end that. inSuspended alone would close
	// it in a frozen plan.
	"/werbot.ee.v1.CloudService/OpenPortal": inSuspended | inBlocked | inFrozen,
	// Removes the settings of the own bucket and no object.
	werbotv1connect.OrgStorageServiceDeleteStorageProcedure: inFrozen,

	// Reads by its name, but the first call makes the CA of the organization.
	werbotv1connect.SecretStoreServiceGetWorkloadIdentityProcedure: inFrozen,
	// The same: the first call makes the signing key.
	werbotv1connect.AppServiceGetSAMLIdPProcedure: inFrozen,

	// A frozen plan closes settings, not access: requests and approvals, runs of
	// agents, sessions, applications, clusters, consoles, certificates, CLI logins and
	// their consent, the own MCP connections and locks go on.
	werbotv1connect.AccessRequestServiceCreateRequestProcedure:        inFrozen,
	werbotv1connect.AccessRequestServiceApproveProcedure:              inFrozen,
	werbotv1connect.AccessRequestServiceDenyProcedure:                 inFrozen,
	werbotv1connect.AccessRequestServiceCancelProcedure:               inFrozen,
	werbotv1connect.AccessRequestServiceRevokeGrantProcedure:          inFrozen,
	werbotv1connect.AccessRequestServiceReviewBreakGlassProcedure:     inFrozen,
	werbotv1connect.AccessRequestServiceExplainCommandProcedure:       inFrozen,
	werbotv1connect.AgentServiceEndRunProcedure:                       inFrozen,
	werbotv1connect.AgentServiceResumeRunProcedure:                    inFrozen,
	werbotv1connect.AgentServiceRecordToolCallProcedure:               inFrozen,
	werbotv1connect.AgentServiceFinishToolCallProcedure:               inFrozen,
	werbotv1connect.AgentServiceProposePlanProcedure:                  inFrozen,
	werbotv1connect.SessionServiceTerminateSessionProcedure:           inFrozen,
	werbotv1connect.SessionServiceModerateSessionProcedure:            inFrozen,
	werbotv1connect.AppServiceOpenAppProcedure:                        inFrozen,
	werbotv1connect.AppServiceOpenAppTokenProcedure:                   inFrozen,
	werbotv1connect.AppServiceOpenConsoleProcedure:                    inFrozen,
	werbotv1connect.OAuthConsentServiceApproveAppAuthRequestProcedure: inFrozen,
	werbotv1connect.CertServiceIssueUserCertProcedure:                 inFrozen,
	werbotv1connect.CLISessionServiceRevokeCLISessionProcedure:        inFrozen,
	werbotv1connect.OAuthConsentServiceApproveAuthRequestProcedure:    inFrozen,
	werbotv1connect.OAuthConsentServiceDenyAuthRequestProcedure:       inFrozen,
	werbotv1connect.OAuthConsentServiceLookupDeviceCodeProcedure:      inFrozen,
	werbotv1connect.OAuthConsentServiceApproveDeviceCodeProcedure:     inFrozen,
	werbotv1connect.OAuthConsentServiceDenyDeviceCodeProcedure:        inFrozen,
	werbotv1connect.MCPUpstreamServiceConnectProcedure:                inFrozen,
	werbotv1connect.MCPUpstreamServiceDisconnectProcedure:             inFrozen,
	werbotv1connect.LockServiceCreateLockProcedure:                    inFrozen,
	werbotv1connect.LockServiceDeleteLockProcedure:                    inFrozen,

	// These settings only take access away, each by its own rules (the last owner,
	// the second factor). RemoveTeamMember is not one: a team can carry a rule or a
	// lock, which end for a person who leaves it.
	werbotv1connect.MemberServiceRemoveMemberProcedure:             inFrozen,
	werbotv1connect.AccessServiceDeleteBindingProcedure:            inFrozen,
	werbotv1connect.AppServiceDeleteOIDCClientProcedure:            inFrozen,
	werbotv1connect.GatewayServiceDeleteAppsCertProcedure:          inFrozen,
	werbotv1connect.HostServiceRevokeHostProcedure:                 inFrozen,
	werbotv1connect.HostServiceRevokeJoinTokenProcedure:            inFrozen,
	werbotv1connect.GatewayServiceRevokeJoinTokenProcedure:         inFrozen,
	werbotv1connect.GatewayServiceDeleteGatewayInstanceProcedure:   inFrozen,
	werbotv1connect.AgentProfileServiceRevokeAgentProfileProcedure: inFrozen,
	werbotv1connect.SSHKeyServiceDeleteSSHKeyProcedure:             inFrozen,
	// An agent gets a changed tool back only after an approval. ApprovePin itself
	// refuses any other tool while the plan is frozen (inventory.DecideToolPin).
	werbotv1connect.MCPToolServiceApprovePinProcedure: inFrozen,
	werbotv1connect.MCPToolServiceBlockPinProcedure:   inFrozen,
	// An owner can leave without paying first. The core writes nothing to the plan.
	werbotv1connect.OrganizationServiceDeleteOrganizationProcedure: inFrozen,

	// The person, not the organization: signing in and out, the second factor
	// (an export needs a fresh one), the profile, another organization.
	werbotv1connect.AuthServiceGetSetupStateProcedure:              always,
	werbotv1connect.AuthServiceSetupProcedure:                      always,
	werbotv1connect.AuthServiceStartLoginProcedure:                 always,
	werbotv1connect.AuthServiceLoginProcedure:                      always,
	werbotv1connect.AuthServiceCompleteMFAProcedure:                always,
	werbotv1connect.AuthServiceLogoutProcedure:                     always,
	werbotv1connect.AuthServiceGetSessionProcedure:                 always,
	werbotv1connect.AuthServiceRequestPasswordResetProcedure:       always,
	werbotv1connect.AuthServiceResetPasswordProcedure:              always,
	werbotv1connect.AuthServiceConfirmEmailChangeProcedure:         always,
	werbotv1connect.AuthServiceBeginStepUpProcedure:                always,
	werbotv1connect.AuthServiceCompleteStepUpProcedure:             always,
	werbotv1connect.AuthServiceListIdentityProvidersProcedure:      always,
	werbotv1connect.AuthServiceLoginExternalProcedure:              always,
	werbotv1connect.AuthServiceListMyOrganizationsProcedure:        always,
	werbotv1connect.AuthServiceSwitchOrganizationProcedure:         always,
	werbotv1connect.MFAServiceListFactorsProcedure:                 always,
	werbotv1connect.MFAServiceEnrollTOTPProcedure:                  always,
	werbotv1connect.MFAServiceConfirmTOTPProcedure:                 always,
	werbotv1connect.MFAServiceGenerateRecoveryCodesProcedure:       always,
	werbotv1connect.MFAServiceDeleteFactorProcedure:                always,
	werbotv1connect.MFAServiceBeginWebAuthnRegistrationProcedure:   always,
	werbotv1connect.MFAServiceFinishWebAuthnRegistrationProcedure:  always,
	werbotv1connect.MFAChallengeServiceGetChallengeProcedure:       always,
	werbotv1connect.MFAChallengeServiceConfirmChallengeProcedure:   always,
	werbotv1connect.ProfileServiceGetProfileProcedure:              always,
	werbotv1connect.ProfileServiceUpdateProfileProcedure:           always,
	werbotv1connect.ProfileServiceCancelEmailChangeProcedure:       always,
	werbotv1connect.ProfileServiceChangePasswordProcedure:          always,
	werbotv1connect.ProfileServiceRequestAccountDeletionProcedure:  always,
	werbotv1connect.ProfileServiceConfirmAccountDeletionProcedure:  always,
	werbotv1connect.OrganizationServiceCreateOrganizationProcedure: always,
	// The invitation names the organization; identity checks its state.
	werbotv1connect.MemberServiceAcceptInviteProcedure: always,

	// The installation. An instance admin works in some organization, whatever
	// its state is.
	werbotv1connect.SystemServiceGetVersionProcedure:               always,
	werbotv1connect.SystemServiceListCountriesProcedure:            always,
	werbotv1connect.SystemServiceGetClientIPProcedure:              always,
	werbotv1connect.SystemServiceGetFeaturesProcedure:              always,
	werbotv1connect.InstanceServiceListOrganizationsProcedure:      always,
	werbotv1connect.InstanceServiceCreateOrganizationProcedure:     always,
	werbotv1connect.InstanceServiceSuspendOrganizationProcedure:    always,
	werbotv1connect.InstanceServiceResumeOrganizationProcedure:     always,
	werbotv1connect.InstanceServiceDeleteOrganizationProcedure:     always,
	werbotv1connect.InstanceServiceGetInstanceSettingsProcedure:    always,
	werbotv1connect.InstanceServiceUpdateInstanceSettingsProcedure: always,
	werbotv1connect.InstanceServiceListInstanceAuditProcedure:      always,
	werbotv1connect.InstanceServiceDeleteUserProcedure:             always,
	werbotv1connect.InstanceServiceListInstanceAdminsProcedure:     always,
	werbotv1connect.InstanceServiceRemoveInstanceAdminProcedure:    always,
	werbotv1connect.LicenseServiceGetLicenseProcedure:              always,
	werbotv1connect.LicenseServiceSetLicenseProcedure:              always,
	werbotv1connect.LicenseServiceDeleteLicenseProcedure:           always,

	// The state is that of the own organization, not of the one that gets help.
	werbotv1connect.SupportAccessServiceRequestAccessProcedure: always,
	werbotv1connect.SupportAccessServiceEndAccessProcedure:     always,

	// The module cloud of werbot-ee, whose generated names the core does not import.
	// Each method decides alone who may call it. Signing up makes another account and
	// organization, and nobody has to be signed in for it.
	"/werbot.ee.v1.SignupService/GetSignupConfig": always,
	"/werbot.ee.v1.SignupService/StartSignup":     always,
	"/werbot.ee.v1.SignupService/CompleteSignup":  always,
	// Of the installation, only for instance admins, as InstanceService.
	"/werbot.ee.v1.CloudOperatorService/ListOrganizations":   always,
	"/werbot.ee.v1.CloudOperatorService/SetOrganizationPlan": always,
	"/werbot.ee.v1.CloudOperatorService/UpdatePlan":          always,
	"/werbot.ee.v1.CloudOperatorService/ListAbuse":           always,
	"/werbot.ee.v1.CloudOperatorService/ResolveAbuse":        always,
	"/werbot.ee.v1.CloudOperatorService/ListGatewayVersions": always,
	"/werbot.ee.v1.CloudOperatorService/GetCloudSettings":    always,
	"/werbot.ee.v1.CloudOperatorService/UpdateCloudSettings": always,
	"/werbot.ee.v1.CloudOperatorService/GetBillingSettings":  always,
	"/werbot.ee.v1.CloudOperatorService/SetBillingSettings":  always,
	"/werbot.ee.v1.CloudOperatorService/SendPasswordLink":    always,
}

// readsByName reports whether the procedure "/<service>/<method>", of the core or
// of a module, is a reading one by its name.
func readsByName(procedure string) bool {
	_, method, _ := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	return strings.HasPrefix(method, "Get") || strings.HasPrefix(method, "List")
}

// classify returns where a request is served. mutating are the procedures of
// modules that change settings: a frozen plan closes only those of them.
func classify(httpMethod, path string, mutating map[string]bool) served {
	switch {
	case strings.HasPrefix(path, connectPrefix):
		return classifyProcedure(path, mutating)
	case strings.HasPrefix(path, "/api/oidc/"), strings.HasPrefix(path, "/api/sso/"):
		return always // sign-in
	case strings.HasPrefix(path, "/api/recordings/"), strings.HasPrefix(path, exportsPath):
		if httpMethod == http.MethodGet || httpMethod == http.MethodHead {
			return reading
		}
		return inFrozen
	case strings.HasPrefix(path, "/api/"), strings.HasPrefix(path, "/v1/"):
		// terminals, live sessions, the SSH relay, and every path of a module: the
		// core does not know which of them read
		return inFrozen
	}
	// The web interface, health, OAuth. A new path of the core that is not under
	// /api/ or /v1/ lands here too, and no test asks for a decision about it. /saml/
	// does on purpose: it shows public certificates, also during a purge, and the
	// sign-in itself needs OpenConsole, which the gate refuses.
	return always
}

func classifyProcedure(procedure string, mutating map[string]bool) served {
	if s, ok := procedures[procedure]; ok {
		return s
	}
	var s served
	if readsByName(procedure) {
		s = reading
	}
	if strings.HasPrefix(procedure, "/werbot.ee.") {
		if s |= inFrozen; mutating[procedure] {
			s &^= inFrozen
		}
	}
	return s
}
