package orglife

import (
	"strings"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// endsOwnAccess are procedures outside the gate, of the person and not of the
// organization, that end an access all the same. A new password or email revokes the
// CLI sessions, and the agent runs of these end with their sessions; a password reset
// ends the support access to other organizations too.
var endsOwnAccess = map[string]bool{
	werbotv1connect.SupportAccessServiceEndAccessProcedure:        true,
	werbotv1connect.ProfileServiceConfirmAccountDeletionProcedure: true,
	werbotv1connect.ProfileServiceChangePasswordProcedure:         true,
	werbotv1connect.AuthServiceResetPasswordProcedure:             true,
	werbotv1connect.AuthServiceConfirmEmailChangeProcedure:        true,
}

// readsOnly are procedures, those of modules too, that change no access though their
// names do not say that they read (readsByName). Some open an access: that ends none.
var readsOnly = map[string]bool{
	werbotv1connect.AccessRequestServiceExplainCommandProcedure:       true,
	werbotv1connect.AppServiceOpenAppProcedure:                        true,
	werbotv1connect.AppServiceOpenAppTokenProcedure:                   true,
	werbotv1connect.AppServiceOpenConsoleProcedure:                    true,
	werbotv1connect.AuditSinkServiceTestProcedure:                     true,
	werbotv1connect.OAuthConsentServiceApproveAppAuthRequestProcedure: true,
	werbotv1connect.OAuthConsentServiceLookupDeviceCodeProcedure:      true,
	werbotv1connect.PolicyServiceCheckAccessProcedure:                 true,
	werbotv1connect.PolicyServiceTestCommandProcedure:                 true,

	"/werbot.ee.v1.AIService/Summarize":                  true,
	"/werbot.ee.v1.AIService/ExplainRisk":                true,
	"/werbot.ee.v1.AIService/DraftPolicy":                true,
	"/werbot.ee.v1.AIService/SearchAudit":                true,
	"/werbot.ee.v1.ChannelService/TestChannel":           true,
	"/werbot.ee.v1.EnterpriseIdPService/TestConnection":  true,
	"/werbot.ee.v1.ITSMService/TestConnection":           true,
	"/werbot.ee.v1.KeyStoreService/Test":                 true,
	"/werbot.ee.v1.PIIService/TestRule":                  true,
	"/werbot.ee.v1.PolicySimulationService/Simulate":     true,
	"/werbot.ee.v1.PolicySimulationService/WhoCanAccess": true,
	"/werbot.ee.v1.PolicySimulationService/UnusedAccess": true,
	"/werbot.ee.v1.SSFService/VerifyStream":              true,
}

// MayEndAccess reports whether path is a procedure that may take an access away from
// somebody: every one that neither reads nor is only about the person who calls it, so
// a new one counts without a decision. It also counts changes that end nothing, such as
// that of a domain. The methods of InstanceService are outside the gate and count.
func MayEndAccess(path string) bool {
	if !strings.HasPrefix(path, connectPrefix) || readsByName(path) || readsOnly[path] {
		return false
	}
	s := classifyProcedure(path, nil)
	return s != reading && s&always == 0 || endsOwnAccess[path] || strings.HasPrefix(path, "/"+werbotv1connect.InstanceServiceName+"/")
}
