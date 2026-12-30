package orglife

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

const refusedBlocked = "organization blocked: failed precondition"

// blockedOpen are all methods that a blocked organization still serves, and why.
// Everything else is closed there, reading too: a new method of gateDecisions is closed
// without a line here, and one that is open in every state (always) fails without one.
// internal/app has the same table for the paths (blockedPaths).
//
//	person        about the caller: sign-in and sign-out, second factor, profile
//	other         about another organization than the blocked one
//	installation  of the server; the service itself asks for an instance admin
//	owner         to an owner alone
const blockedOpen = `
person werbot.v1.AuthService GetSetupState Setup StartLogin Login CompleteMFA Logout GetSession RequestPasswordReset ResetPassword ConfirmEmailChange
person werbot.v1.AuthService BeginStepUp CompleteStepUp ListIdentityProviders LoginExternal
person werbot.v1.MFAChallengeService GetChallenge ConfirmChallenge
person werbot.v1.MFAService ListFactors EnrollTOTP ConfirmTOTP GenerateRecoveryCodes DeleteFactor BeginWebAuthnRegistration FinishWebAuthnRegistration
person werbot.v1.ProfileService GetProfile UpdateProfile CancelEmailChange ChangePassword RequestAccountDeletion ConfirmAccountDeletion

other werbot.v1.AuthService ListMyOrganizations SwitchOrganization
other werbot.v1.MemberService AcceptInvite
other werbot.v1.OrganizationService CreateOrganization
other werbot.v1.SupportAccessService RequestAccess EndAccess
other werbot.ee.v1.SignupService GetSignupConfig StartSignup CompleteSignup

installation werbot.v1.SystemService GetVersion ListCountries GetClientIP GetFeatures
installation werbot.v1.InstanceService ListOrganizations CreateOrganization SuspendOrganization ResumeOrganization DeleteOrganization
installation werbot.v1.InstanceService GetInstanceSettings UpdateInstanceSettings ListInstanceAudit DeleteUser ListInstanceAdmins RemoveInstanceAdmin
installation werbot.v1.LicenseService GetLicense SetLicense DeleteLicense
installation werbot.ee.v1.CloudOperatorService ListOrganizations ListAbuse ListGatewayVersions GetCloudSettings GetBillingSettings
installation werbot.ee.v1.CloudOperatorService SetOrganizationPlan UpdatePlan ResolveAbuse UpdateCloudSettings SetBillingSettings SendPasswordLink

owner werbot.ee.v1.CloudService OpenPortal
`

// openWhileBlocked maps each procedure of blockedOpen to its reason.
func openWhileBlocked(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for line := range strings.Lines(blockedOpen) {
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		require.Contains(t, []string{"person", "other", "installation", "owner"}, words[0], line)
		for _, method := range words[2:] {
			procedure := "/" + words[1] + "/" + method
			require.NotContains(t, out, procedure)
			out[procedure] = words[0]
		}
	}
	return out
}

// TestGateBlockedServesOnlyDecided: of all methods a blocked organization serves those of
// blockedOpen, to nobody more than their line says, and no other one, whatever the role is.
// The active organization B is served all of them.
func TestGateBlockedServesOnlyDecided(t *testing.T) {
	open := openWhileBlocked(t)
	all := maps.Clone(decided(t)) // TestGateClassifiesEveryProcedure: every method is in it
	for procedure := range procedures {
		all[procedure] = 0 // those of modules that the core names
	}
	for _, procedure := range []string{"CloudService/GetPlan", "CloudService/ChangePlan", "MSPService/ListChildren", "ScimService/GetToken", "NewService/New"} {
		all[eePrefix+procedure] = 0
	}
	for procedure := range open {
		assert.Contains(t, all, procedure, "a decision about no method")
	}
	r := newGateRig()
	for _, role := range []string{principal.RoleOwner, principal.RoleAdmin, principal.RoleMember} {
		p := principal.Principal{UserID: uuid.New(), OrgID: r.a, Role: role, OrgState: orgstate.Blocked}
		neighbor := principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: role, OrgState: orgstate.Active}
		for _, procedure := range slices.Sorted(maps.Keys(all)) {
			_, refusal := r.ask(t, procedure, &neighbor)
			require.Empty(t, refusal, "control: %s of B", procedure)
			why, ok := open[procedure]
			want := refusedBlocked
			if ok && (why != "owner" || role == principal.RoleOwner) {
				want = ""
			}
			_, refusal = r.ask(t, procedure, &p)
			assert.Equal(t, want, refusal, "%s as %s: decide in blockedOpen", procedure, role)
		}
	}
}

// TestGateBlockedSupport: support of the installation that is in a blocked organization is
// no owner there and gets nothing of it.
func TestGateBlockedSupport(t *testing.T) {
	r := newGateRig()
	support := principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: principal.RoleAdmin, OrgState: orgstate.Blocked, SupportRequestID: new(uuid.New())}
	for _, request := range []string{readCore, changeCore, recording, download, terminal, modulePath, eePrefix + "CloudService/OpenPortal"} {
		status, refusal := r.ask(t, request, &support)
		assert.Equal(t, refusedBlocked, refusal, request)
		if strings.Contains(request, exportsPath) {
			assert.Equal(t, http.StatusConflict, status, "403 asks for a second factor")
		}
	}
}
