package supportaccess

import (
	"net/http"
	"strings"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// decision says what support may do with a method or a path.
type decision uint8

const (
	closed   decision = iota // also everything nobody decided about
	opened                   // as every member with the same role
	own                      // only what belongs to the person: served with the role member
	tested                   // opened, a connection test (testConnection)
	recorded                 // approved access only, the event of the view first (approved, recordView)
	watched                  // approved access only; the event is written with the ticket of the live view
)

// procedures has the core procedures that are not closed. One that is missing here
// is refused: TestSupportDecidesEveryProcedure asks for a decision about a new one.
var procedures = map[string]decision{
	werbotv1connect.AccessServiceListBindingsProcedure: opened,

	// access refuses break-glass and lets a person of the customer decide.
	werbotv1connect.AccessRequestServiceCreateRequestProcedure: opened,
	werbotv1connect.AccessRequestServiceListRequestsProcedure:  opened,
	werbotv1connect.AccessRequestServiceGetRequestProcedure:    opened,
	werbotv1connect.AccessRequestServiceListGrantsProcedure:    opened,
	werbotv1connect.AccessRequestServiceCancelProcedure:        own,
	werbotv1connect.AccessRequestServiceRevokeGrantProcedure:   own,

	werbotv1connect.AgentServiceListAgentsProcedure:                    opened,
	werbotv1connect.AgentServiceListRunsProcedure:                      opened,
	werbotv1connect.AgentServiceGetRunProcedure:                        opened,
	werbotv1connect.AgentProfileServiceListAgentProfilesProcedure:      opened,
	werbotv1connect.ApprovalPolicyServiceListApprovalPoliciesProcedure: opened,
	werbotv1connect.AppServiceGetOIDCClientProcedure:                   opened,

	werbotv1connect.AuditServiceListEventsProcedure:        opened,
	werbotv1connect.AuditServiceGetEventProcedure:          opened,
	werbotv1connect.AuditSinkServiceListProcedure:          opened,
	werbotv1connect.AuditSinkServiceListSinkKindsProcedure: opened,
	werbotv1connect.AuditSinkServiceTestProcedure:          tested,

	// Signing in and links from mails do not use the session of support.
	werbotv1connect.AuthServiceGetSetupStateProcedure:         opened,
	werbotv1connect.AuthServiceSetupProcedure:                 opened,
	werbotv1connect.AuthServiceStartLoginProcedure:            opened,
	werbotv1connect.AuthServiceLoginProcedure:                 opened,
	werbotv1connect.AuthServiceCompleteMFAProcedure:           opened,
	werbotv1connect.AuthServiceRequestPasswordResetProcedure:  opened,
	werbotv1connect.AuthServiceResetPasswordProcedure:         opened,
	werbotv1connect.AuthServiceConfirmEmailChangeProcedure:    opened,
	werbotv1connect.AuthServiceListIdentityProvidersProcedure: opened,
	werbotv1connect.AuthServiceLoginExternalProcedure:         opened,
	werbotv1connect.AuthServiceLogoutProcedure:                own,
	werbotv1connect.AuthServiceGetSessionProcedure:            own,
	werbotv1connect.AuthServiceBeginStepUpProcedure:           own,
	werbotv1connect.AuthServiceCompleteStepUpProcedure:        own,
	werbotv1connect.AuthServiceListMyOrganizationsProcedure:   own,
	werbotv1connect.AuthServiceSwitchOrganizationProcedure:    own,

	werbotv1connect.CAServiceListCAsProcedure:                             opened,
	werbotv1connect.CLISessionServiceListCLISessionsProcedure:             opened,
	werbotv1connect.GatewayServiceListGatewaysProcedure:                   opened,
	werbotv1connect.GatewayServiceListJoinTokensProcedure:                 opened,
	werbotv1connect.HostServiceListHostsProcedure:                         opened,
	werbotv1connect.HostServiceListJoinTokensProcedure:                    opened,
	werbotv1connect.IdentityProviderServiceListIdentityProvidersProcedure: opened,
	werbotv1connect.IdentityProviderServiceGetIdentityProviderProcedure:   opened,
	werbotv1connect.LockServiceListLocksProcedure:                         opened,
	werbotv1connect.MCPToolServiceListPinsProcedure:                       opened,
	werbotv1connect.MCPUpstreamServiceListConnectionsProcedure:            own,
	werbotv1connect.MemberServiceListMembersProcedure:                     opened,
	werbotv1connect.MFAServiceListFactorsProcedure:                        own,
	werbotv1connect.MFAChallengeServiceGetChallengeProcedure:              own,
	werbotv1connect.MFAChallengeServiceConfirmChallengeProcedure:          own,
	werbotv1connect.OrganizationServiceListDomainsProcedure:               opened,
	werbotv1connect.ProfileServiceGetProfileProcedure:                     own,
	werbotv1connect.SSHKeyServiceListSSHKeysProcedure:                     own,
	werbotv1connect.TeamServiceListTeamsProcedure:                         opened,
	werbotv1connect.UsageServiceGetUsageProcedure:                         opened,

	// Showing and refusing a sign-in of a client gives nobody a key.
	werbotv1connect.OAuthConsentServiceGetAuthRequestProcedure:   opened,
	werbotv1connect.OAuthConsentServiceDenyAuthRequestProcedure:  opened,
	werbotv1connect.OAuthConsentServiceLookupDeviceCodeProcedure: opened,
	werbotv1connect.OAuthConsentServiceDenyDeviceCodeProcedure:   opened,

	werbotv1connect.PolicyServiceGetResourceRulesProcedure:   opened,
	werbotv1connect.PolicyServiceListCommandRulesProcedure:   opened,
	werbotv1connect.PolicyServiceListClassRulesProcedure:     opened,
	werbotv1connect.PolicyServiceListCustomPoliciesProcedure: opened,
	werbotv1connect.PolicyServiceListPathRulesProcedure:      opened,
	werbotv1connect.PolicyServiceListTerminalRulesProcedure:  opened,
	werbotv1connect.PolicyServiceListMFARulesProcedure:       opened,
	werbotv1connect.PolicyServiceCheckAccessProcedure:        opened,
	werbotv1connect.PolicyServiceTestCommandProcedure:        opened,

	werbotv1connect.ResourcePresetServiceListResourcePresetsProcedure: opened,
	werbotv1connect.ResourceServiceListResourceTypesProcedure:         opened,
	werbotv1connect.ResourceServiceListResourcesProcedure:             opened,
	werbotv1connect.ResourceServiceListAccessibleResourcesProcedure:   opened,
	werbotv1connect.ResourceServiceGetResourceProcedure:               opened,
	werbotv1connect.SecretStoreServiceListSecretStoresProcedure:       opened,
	werbotv1connect.SecretStoreServiceListSecretStoreKindsProcedure:   opened,
	werbotv1connect.SettingsServiceGetSettingsProcedure:               opened,

	werbotv1connect.SessionServiceListSessionsProcedure:     opened,
	werbotv1connect.SessionServiceGetSessionProcedure:       opened,
	werbotv1connect.SessionServiceVerifyRecordingProcedure:  opened,
	werbotv1connect.SessionServiceTerminateSessionProcedure: own,

	// Whoever asks or decides about support does it in the own organization.
	werbotv1connect.SupportAccessServiceListRequestsProcedure: opened,
	werbotv1connect.SupportAccessServiceGetRequestProcedure:   opened,
	werbotv1connect.SupportAccessServiceEndAccessProcedure:    own,

	werbotv1connect.SystemServiceGetVersionProcedure:    opened,
	werbotv1connect.SystemServiceListCountriesProcedure: opened,
	werbotv1connect.SystemServiceGetClientIPProcedure:   opened,
	werbotv1connect.SystemServiceGetFeaturesProcedure:   opened,
}

// moduleTests are the connection tests of modules. Like every procedure of a module
// they are closed without the option support (modules.SupportProcedures).
var moduleTests = map[string]bool{
	"/werbot.ee.v1.EnterpriseIdPService/TestConnection": true,
	"/werbot.ee.v1.ITSMService/TestConnection":          true,
	"/werbot.ee.v1.KeyStoreService/Test":                true,
	"/werbot.ee.v1.SSFService/VerifyStream":             true,
}

// recordingsPath is where the mux has the recordings of sessions.
const recordingsPath = "/api/recordings/"

// paths has the patterns of the mux, but for those of procedures, that are not
// closed: TestSupportDecidesEveryPath asks for a decision about a new one. "/" is
// the web interface, which also answers what no other pattern matches.
var paths = map[string]decision{
	"/":                                     opened,
	"/healthz":                              opened,
	"/readyz":                               opened,
	"/install.sh":                           opened,
	"/.well-known/":                         opened,
	"/.well-known/oauth-protected-resource": opened,
	"/.well-known/oauth-protected-resource/mcp": opened,

	// Signing in. A client gets its key only from the two approvals of
	// OAuthConsentService, which are closed.
	"/oauth/":               opened,
	"GET /oauth/mcp-client": opened,
	"/api/oidc/":            opened,
	"/api/sso/":             opened,
	"/api/ee/sso/saml/":     opened, // of a module: public metadata
	"/saml/":                opened, // public metadata and the way to the web interface; OpenConsole is closed

	"GET /api/terminal":                own,
	"GET " + recordingsPath + "{file}": recorded,
	"GET /api/sessions/{id}/live":      watched,
}

// classify returns the decision about r. open are the procedures of modules with the
// option support. A path is known by the pattern that serves it.
func classify(mux *http.ServeMux, open map[string]bool, r *http.Request) decision {
	if !strings.HasPrefix(r.URL.Path, connectPrefix) {
		_, pattern := mux.Handler(r)
		return paths[pattern]
	}
	switch procedure := r.URL.Path; {
	case !open[procedure]:
		return procedures[procedure]
	case moduleTests[procedure]:
		return tested
	}
	return opened
}
