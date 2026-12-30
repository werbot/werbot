package app

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
)

func TestFreshMFAProcedures(t *testing.T) {
	want := []string{
		werbotv1connect.AccessRequestServiceApproveProcedure,
		werbotv1connect.AccessRequestServiceDenyProcedure,
		werbotv1connect.AccessRequestServiceRevokeGrantProcedure,
		werbotv1connect.AccessRequestServiceReviewBreakGlassProcedure,
		werbotv1connect.ApprovalPolicyServiceCreateApprovalPolicyProcedure,
		werbotv1connect.ApprovalPolicyServiceUpdateApprovalPolicyProcedure,
		werbotv1connect.ApprovalPolicyServiceDeleteApprovalPolicyProcedure,
		werbotv1connect.LockServiceCreateLockProcedure,
		werbotv1connect.LockServiceDeleteLockProcedure,
		werbotv1connect.PolicyServiceSetResourceRulesProcedure,
		werbotv1connect.PolicyServiceCreateCommandRuleProcedure,
		werbotv1connect.PolicyServiceUpdateCommandRuleProcedure,
		werbotv1connect.PolicyServiceDeleteCommandRuleProcedure,
		werbotv1connect.PolicyServiceCreateClassRuleProcedure,
		werbotv1connect.PolicyServiceDeleteClassRuleProcedure,
		werbotv1connect.PolicyServiceCreateCustomPolicyProcedure,
		werbotv1connect.PolicyServiceUpdateCustomPolicyProcedure,
		werbotv1connect.PolicyServiceDeleteCustomPolicyProcedure,
		werbotv1connect.PolicyServiceCreatePathRuleProcedure,
		werbotv1connect.PolicyServiceUpdatePathRuleProcedure,
		werbotv1connect.PolicyServiceDeletePathRuleProcedure,
		werbotv1connect.PolicyServiceCreateTerminalRuleProcedure,
		werbotv1connect.PolicyServiceDeleteTerminalRuleProcedure,
		werbotv1connect.PolicyServiceCreateMFARuleProcedure,
		werbotv1connect.PolicyServiceUpdateMFARuleProcedure,
		werbotv1connect.PolicyServiceDeleteMFARuleProcedure,
		werbotv1connect.AccessServiceCreateBindingProcedure,
		werbotv1connect.AccessServiceDeleteBindingProcedure,
		werbotv1connect.GatewayServiceCreateJoinTokenProcedure,
		werbotv1connect.GatewayServiceCreateGatewayProcedure,
		werbotv1connect.GatewayServiceDeleteGatewayProcedure,
		werbotv1connect.GatewayServiceSetAppsDomainProcedure,
		werbotv1connect.GatewayServiceDeleteAppsCertProcedure,
		werbotv1connect.MemberServiceUpdateMemberRoleProcedure,
		werbotv1connect.MemberServiceRemoveMemberProcedure,
		werbotv1connect.MemberServiceInviteMemberProcedure,
		werbotv1connect.MemberServiceReactivateMemberProcedure,
		werbotv1connect.TeamServiceAddTeamMemberProcedure,
		werbotv1connect.TeamServiceRemoveTeamMemberProcedure,
		werbotv1connect.ResourceServiceSetCredentialProcedure,
		werbotv1connect.ResourceServiceClearCredentialProcedure,
		werbotv1connect.ResourceServiceClearHostKeyProcedure,
		werbotv1connect.MCPToolServiceApprovePinProcedure,
		werbotv1connect.MCPToolServiceBlockPinProcedure,
		werbotv1connect.SettingsServiceUpdateSettingsProcedure,
		werbotv1connect.IdentityProviderServiceCreateIdentityProviderProcedure,
		werbotv1connect.IdentityProviderServiceUpdateIdentityProviderProcedure,
		werbotv1connect.IdentityProviderServiceDeleteIdentityProviderProcedure,
		werbotv1connect.CAServiceStartRotationProcedure,
		werbotv1connect.CAServiceFinishRotationProcedure,
		werbotv1connect.HostServiceRevokeHostProcedure,
		werbotv1connect.HostServiceCreateJoinTokenProcedure,
		werbotv1connect.HostServiceRevokeJoinTokenProcedure,
		werbotv1connect.AuditSinkServiceCreateProcedure,
		werbotv1connect.AuditSinkServiceUpdateProcedure,
		werbotv1connect.AuditSinkServiceDeleteProcedure,
		werbotv1connect.AuditSinkServiceResetProcedure,
		werbotv1connect.SecretStoreServiceCreateSecretStoreProcedure,
		werbotv1connect.SecretStoreServiceUpdateSecretStoreProcedure,
		werbotv1connect.SecretStoreServiceDeleteSecretStoreProcedure,
		werbotv1connect.LicenseServiceSetLicenseProcedure,
		werbotv1connect.LicenseServiceDeleteLicenseProcedure,
		werbotv1connect.SessionServiceModerateSessionProcedure,
		werbotv1connect.OrganizationServiceAddDomainProcedure,
		werbotv1connect.OrganizationServiceVerifyDomainProcedure,
		werbotv1connect.OrganizationServiceDeleteDomainProcedure,
		werbotv1connect.OrganizationServiceDeleteOrganizationProcedure,
		werbotv1connect.OrganizationServiceRestoreOrganizationProcedure,
		werbotv1connect.OrgStorageServiceSetStorageProcedure,
		werbotv1connect.OrgStorageServiceDeleteStorageProcedure,
		werbotv1connect.OrgExportServiceStartExportProcedure,
		werbotv1connect.InstanceServiceCreateOrganizationProcedure,
		werbotv1connect.InstanceServiceSuspendOrganizationProcedure,
		werbotv1connect.InstanceServiceResumeOrganizationProcedure,
		werbotv1connect.InstanceServiceDeleteOrganizationProcedure,
		werbotv1connect.InstanceServiceUpdateInstanceSettingsProcedure,
		werbotv1connect.InstanceServiceDeleteUserProcedure,
		werbotv1connect.InstanceServiceRemoveInstanceAdminProcedure,
		werbotv1connect.SupportAccessServiceRequestAccessProcedure,
		werbotv1connect.SupportAccessServiceApproveRequestProcedure,
		werbotv1connect.SupportAccessServiceDenyRequestProcedure,
		werbotv1connect.SupportAccessServiceRevokeAccessProcedure,
		werbotv1connect.AppServiceSetOIDCClientProcedure,
		werbotv1connect.AppServiceRotateOIDCSecretProcedure,
		werbotv1connect.AppServiceDeleteOIDCClientProcedure,
		werbotv1connect.AppServiceRotateSAMLKeyProcedure,
	}
	got := freshMFAProcedures()
	assert.Len(t, got, len(want))
	for _, p := range want {
		assert.True(t, got[p], p)
	}

	// Every changing method of these services needs a fresh MFA; reads and dry runs do not.
	for _, svc := range []protoreflect.ServiceDescriptor{
		werbotv1.File_werbot_v1_approval_policy_proto.Services().ByName("ApprovalPolicyService"),
		werbotv1.File_werbot_v1_policy_proto.Services().ByName("PolicyService"),
		werbotv1.File_werbot_v1_identity_provider_proto.Services().ByName("IdentityProviderService"),
	} {
		methods := svc.Methods()
		for i := range methods.Len() {
			name := string(methods.Get(i).Name())
			proc := "/" + string(svc.FullName()) + "/" + name
			changes := false
			for _, prefix := range []string{"Create", "Update", "Delete", "Set"} {
				changes = changes || strings.HasPrefix(name, prefix)
			}
			assert.Equal(t, changes, got[proc], proc)
		}
	}
}

// assertFreshMFAMethods checks that exactly the methods named in fresh of
// the service svc need a fresh MFA.
func assertFreshMFAMethods(t *testing.T, svc protoreflect.ServiceDescriptor, fresh ...string) {
	t.Helper()
	got := freshMFAProcedures()
	methods := svc.Methods()
	require.Positive(t, methods.Len())
	for i := range methods.Len() {
		name := string(methods.Get(i).Name())
		proc := "/" + string(svc.FullName()) + "/" + name
		assert.Equal(t, slices.Contains(fresh, name), got[proc], proc)
	}
}

// Rotating a CA needs a fresh MFA; listing the CAs does not.
func TestFreshMFAProceduresCA(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_ca_proto.Services().ByName("CAService"), "StartRotation", "FinishRotation")
}

// Setting and deleting the license need a fresh MFA; reading it does not.
func TestFreshMFAProceduresLicense(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_license_proto.Services().ByName("LicenseService"), "SetLicense", "DeleteLicense")
}

// Creating and deleting a pool or a join token and setting or deleting the
// apps domain need a fresh MFA; listing, updating the addresses, revoking a
// token and deleting an instance do not.
func TestFreshMFAProceduresGateway(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_gateway_proto.Services().ByName("GatewayService"),
		"CreateGateway", "DeleteGateway", "CreateJoinToken", "SetAppsDomain", "DeleteAppsCert")
}

// SetAppsDomain 6 min after the factor is refused before it reads the
// certificate; 1 min after, the call reaches the validation.
func TestSetAppsDomainRequiresFreshMFA(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	enrollTOTP(t, newMFAClients(r.web, r.base))
	mfaAgo := func(d string) {
		_, err := r.sys.Exec(ctx, "UPDATE user_session SET mfa_at = now() - $1::interval", d)
		require.NoError(t, err)
	}
	set := func() error {
		_, err := werbotv1connect.NewGatewayServiceClient(r.web, r.base).SetAppsDomain(ctx, connect.NewRequest(&werbotv1.SetAppsDomainRequest{
			GatewayId: uuid.NewString(), Domain: "apps.example.test", CertPem: "not a certificate", KeyPem: "not a key"}))
		return err
	}
	mfaAgo("6 minutes")
	assertDenied(t, set(), "mfa required", "6 min after the factor")
	mfaAgo("1 minute")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(set()), "the gate passes, the certificate is checked")
}

// Revoking a host and creating or revoking a join token need a fresh MFA;
// lists and the public Enroll, BeginRenew and Renew do not.
func TestFreshMFAProceduresHost(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_host_proto.Services().ByName("HostService"), "RevokeHost", "CreateJoinToken", "RevokeJoinToken")
}

// Changing, deleting or resetting an audit sink needs a fresh MFA; listing
// and testing one do not.
func TestFreshMFAProceduresAuditSink(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_audit_proto.Services().ByName("AuditSinkService"), "Create", "Update", "Delete", "Reset")
}

// Creating, updating or deleting a secret store needs a fresh MFA; listing
// the stores does not (Ruling C25).
func TestFreshMFAProceduresSecretStore(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_secret_store_proto.Services().ByName("SecretStoreService"),
		"CreateSecretStore", "UpdateSecretStore", "DeleteSecretStore")
}

// Moderating a session needs a fresh MFA; listing, reading, verifying and
// terminating sessions do not.
func TestFreshMFAProceduresSession(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_session_proto.Services().ByName("SessionService"), "ModerateSession")
}

// Adding, verifying and deleting an organization domain and deleting and
// restoring the organization need a fresh MFA; listing the domains and creating
// an organization do not. An agent run token calls none of them.
func TestDomainProceduresNeedFreshMFA(t *testing.T) {
	svc := werbotv1.File_werbot_v1_organization_proto.Services().ByName("OrganizationService")
	assertFreshMFAMethods(t, svc, "AddDomain", "VerifyDomain", "DeleteDomain", "DeleteOrganization", "RestoreOrganization")
	for proc := range agentic.AgentProcedures {
		assert.NotContains(t, proc, svc.FullName())
	}
}

// Creating an organization for somebody, suspending, resuming and deleting one,
// changing the installation settings, deleting a user and taking the right of an
// instance admin away need a fresh MFA; the lists do not. An agent run token calls none of them.
func TestInstanceProceduresNeedFreshMFA(t *testing.T) {
	svc := werbotv1.File_werbot_v1_instance_proto.Services().ByName("InstanceService")
	assertFreshMFAMethods(t, svc, "CreateOrganization", "SuspendOrganization", "ResumeOrganization", "DeleteOrganization",
		"UpdateInstanceSettings", "DeleteUser", "RemoveInstanceAdmin")
	for proc := range agentic.AgentProcedures {
		assert.NotContains(t, proc, svc.FullName())
	}
}

// Changing the OIDC client of an application or the SAML signing key needs a
// fresh MFA; reading them and opening an application do not.
func TestFreshMFAProceduresApp(t *testing.T) {
	assertFreshMFAMethods(t, werbotv1.File_werbot_v1_app_proto.Services().ByName("AppService"), "SetOIDCClient", "RotateOIDCSecret", "DeleteOIDCClient", "RotateSAMLKey")
}

func assertDenied(t *testing.T, err error, text, name string) {
	t.Helper()
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
	assert.ErrorContains(t, err, text, name)
}

// TestFreshMFAAfterAgentRestriction: served, a run token keeps the stage 12
// answer; the owner's CLI token and browser session need a fresh MFA, and a
// step-up of the CLI token opens the gate for that token.
func TestFreshMFAAfterAgentRestriction(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	run := r.runToken(t, "claude")
	// enrolled through the CLI token: an enrollment in the browser would make that session fresh
	secret := enrollTOTP(t, newMFAClients(&http.Client{Transport: headerTransport{"Authorization", "Bearer " + r.token}}, r.base))
	hc := http.DefaultClient
	reqs := werbotv1connect.NewAccessRequestServiceClient(hc, r.base)
	approve := func(token string) error {
		_, err := reqs.Approve(ctx, withBearer(&werbotv1.ApproveRequest{Id: uuid.NewString()}, token))
		return err
	}

	assertDenied(t, approve(run), "not allowed for agent tokens", "run token")
	assertDenied(t, approve(r.token), "mfa required", "CLI token")
	_, err := werbotv1connect.NewLockServiceClient(r.web, r.base).CreateLock(ctx,
		connect.NewRequest(&werbotv1.CreateLockRequest{TargetType: "all_agents", Reason: "incident"}))
	assertDenied(t, err, "mfa required", "browser session")

	_, err = werbotv1connect.NewAuthServiceClient(hc, r.base).CompleteStepUp(ctx,
		withBearer(&werbotv1.CompleteStepUpRequest{Proof: &werbotv1.CompleteStepUpRequest_TotpCode{TotpCode: totpAt(t, secret, 30*time.Second)}}, r.token))
	require.NoError(t, err)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(approve(r.token)), "the gate passes after the step-up")
	assertDenied(t, approve(run), "not allowed for agent tokens", "run token after the sponsor's step-up")
}

// TestEnrollmentGateAgentToken: with require_mfa all and a sponsor without a
// factor, a run token's allowed procedures answer "mfa enrollment required".
func TestEnrollmentGateAgentToken(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	run := r.runToken(t, "claude")
	_, err := r.sys.Exec(ctx, "UPDATE org_setting SET require_mfa = 'all'")
	require.NoError(t, err)

	_, err = werbotv1connect.NewResourceServiceClient(http.DefaultClient, r.base).ListAccessibleResources(ctx,
		withBearer(&werbotv1.ListAccessibleResourcesRequest{}, run))
	assertDenied(t, err, "mfa enrollment required", "ListAccessibleResources")
	assertDenied(t, r.issueCert(t, run), "mfa enrollment required", "IssueUserCert")
}

// TestChatApproveEnableRequiresFreshMFA: an owner with a factor whose session
// passed it 6 min ago cannot turn chat approval on; 1 min ago it can.
func TestChatApproveEnableRequiresFreshMFA(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	enrollTOTP(t, newMFAClients(r.web, r.base))
	mfaAgo := func(d string) {
		_, err := r.sys.Exec(ctx, "UPDATE user_session SET mfa_at = now() - $1::interval", d)
		require.NoError(t, err)
	}
	pols := werbotv1connect.NewApprovalPolicyServiceClient(r.web, r.base)
	mfaAgo("1 minute")
	created, err := pols.CreateApprovalPolicy(ctx, connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{Name: "prod", Mode: "manual",
		ResourceSelector: &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}}, Requesters: &werbotv1.Subjects{AllUsers: true}}))
	require.NoError(t, err, "positive control: a fresh session")
	id := created.Msg.GetApprovalPolicy().GetId()
	enable := func() error {
		_, err := pols.UpdateApprovalPolicy(ctx, connect.NewRequest(&werbotv1.UpdateApprovalPolicyRequest{Id: id, Name: "prod", Mode: "manual",
			ResourceSelector: &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}},
			Requesters:       &werbotv1.Subjects{AllUsers: true}, ChatApprove: true}))
		return err
	}
	stored := func() (on bool) {
		require.NoError(t, r.sys.QueryRow(ctx, "SELECT chat_approve FROM approval_policy WHERE id = $1", id).Scan(&on))
		return on
	}

	mfaAgo("6 minutes")
	assertDenied(t, enable(), "mfa required", "6 min after the factor")
	assert.False(t, stored(), "unchanged")
	mfaAgo("1 minute")
	require.NoError(t, enable(), "1 min after the factor")
	assert.True(t, stored())
}
