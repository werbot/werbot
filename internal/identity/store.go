package identity

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity/dbq"
)

// Store is the persistence the use cases need.
type Store interface {
	LockSetup(ctx context.Context, key int64) error
	HasUsers(ctx context.Context) (bool, error)
	CreateOrganization(ctx context.Context, name string) (uuid.UUID, error)
	CreateUser(ctx context.Context, arg dbq.CreateUserParams) (uuid.UUID, error)
	CreateMembership(ctx context.Context, arg dbq.CreateMembershipParams) error
	GetLoginUser(ctx context.Context, email string) (dbq.GetLoginUserRow, error)
	CreateSession(ctx context.Context, arg dbq.CreateSessionParams) (int64, error)
	GetSessionByToken(ctx context.Context, tokenHash []byte) (dbq.GetSessionByTokenRow, error)
	ExtendSession(ctx context.Context, arg dbq.ExtendSessionParams) error
	DeleteSession(ctx context.Context, arg dbq.DeleteSessionParams) error
	GetSessionInfo(ctx context.Context, arg dbq.GetSessionInfoParams) (dbq.GetSessionInfoRow, error)
	CreateOneTimeToken(ctx context.Context, arg dbq.CreateOneTimeTokenParams) error
	ConsumeOneTimeToken(ctx context.Context, arg dbq.ConsumeOneTimeTokenParams) (dbq.ConsumeOneTimeTokenRow, error)
	GetResetUser(ctx context.Context, email string) (dbq.GetResetUserRow, error)
	UpdateUserPassword(ctx context.Context, arg dbq.UpdateUserPasswordParams) error
	GetUserOrg(ctx context.Context, userID uuid.UUID) (uuid.UUID, error)
	DeleteUserSessions(ctx context.Context, userID uuid.UUID) error
	GetProfile(ctx context.Context, id uuid.UUID) (dbq.GetProfileRow, error)
	GetCertSubject(ctx context.Context, arg dbq.GetCertSubjectParams) (dbq.GetCertSubjectRow, error)
	UpdateProfile(ctx context.Context, arg dbq.UpdateProfileParams) error
	GetPasswordHash(ctx context.Context, id uuid.UUID) (string, error)
	DeleteOtherUserSessions(ctx context.Context, arg dbq.DeleteOtherUserSessionsParams) error
	VoidPasswordResetTokens(ctx context.Context, userID uuid.UUID) error
	LockOrgOwners(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)
	LockUserOwnedOrgs(ctx context.Context, userID uuid.UUID) ([]dbq.LockUserOwnedOrgsRow, error)
	DeleteUser(ctx context.Context, id uuid.UUID) error
	ListSSHKeys(ctx context.Context, userID uuid.UUID) ([]dbq.ListSSHKeysRow, error)
	CreateSSHKey(ctx context.Context, arg dbq.CreateSSHKeyParams) (dbq.CreateSSHKeyRow, error)
	UpdateSSHKey(ctx context.Context, arg dbq.UpdateSSHKeyParams) (dbq.UpdateSSHKeyRow, error)
	DeleteSSHKey(ctx context.Context, arg dbq.DeleteSSHKeyParams) (string, error)
	LookupSSHKeyUser(ctx context.Context, arg dbq.LookupSSHKeyUserParams) (dbq.LookupSSHKeyUserRow, error)
	LookupLoginUser(ctx context.Context, arg dbq.LookupLoginUserParams) (dbq.LookupLoginUserRow, error)
	ListMembers(ctx context.Context, orgID uuid.UUID) ([]dbq.ListMembersRow, error)
	ListInvites(ctx context.Context, orgID uuid.UUID) ([]dbq.ListInvitesRow, error)
	IsMemberEmail(ctx context.Context, arg dbq.IsMemberEmailParams) (bool, error)
	LockMemberRole(ctx context.Context, arg dbq.LockMemberRoleParams) (dbq.LockMemberRoleRow, error)
	UpdateMemberRole(ctx context.Context, arg dbq.UpdateMemberRoleParams) error
	DeleteMembership(ctx context.Context, arg dbq.DeleteMembershipParams) error
	LockMemberAgents(ctx context.Context, arg dbq.LockMemberAgentsParams) error
	LockUserMemberships(ctx context.Context, userID uuid.UUID) error
	LockUserAgents(ctx context.Context, userID uuid.UUID) error
	ListTeams(ctx context.Context, orgID uuid.UUID) ([]dbq.ListTeamsRow, error)
	TeamMemberIDs(ctx context.Context, arg dbq.TeamMemberIDsParams) ([]uuid.UUID, error)
	CreateTeam(ctx context.Context, arg dbq.CreateTeamParams) (dbq.CreateTeamRow, error)
	RenameTeam(ctx context.Context, arg dbq.RenameTeamParams) (dbq.RenameTeamRow, error)
	DeleteTeam(ctx context.Context, arg dbq.DeleteTeamParams) (string, error)
	RemoveTeamMember(ctx context.Context, arg dbq.RemoveTeamMemberParams) (int64, error)
	TeamAndMemberExist(ctx context.Context, arg dbq.TeamAndMemberExistParams) (bool, error)
	JoinTeam(ctx context.Context, arg dbq.JoinTeamParams) (int64, error)
	UserIDByEmail(ctx context.Context, email string) (uuid.UUID, error)
	JoinOrg(ctx context.Context, arg dbq.JoinOrgParams) error
	UserTeams(ctx context.Context, arg dbq.UserTeamsParams) ([]uuid.UUID, error)
	ListOrgMembers(ctx context.Context, orgID uuid.UUID) ([]dbq.ListOrgMembersRow, error)
	CreateOrgSetting(ctx context.Context, orgID uuid.UUID) error
	GetOrgSettings(ctx context.Context, orgID uuid.UUID) (dbq.GetOrgSettingsRow, error)
	LockOrgSettings(ctx context.Context, orgID uuid.UUID) (dbq.LockOrgSettingsRow, error)
	UpdateOrgSettings(ctx context.Context, arg dbq.UpdateOrgSettingsParams) error
	SetOrgLLMKey(ctx context.Context, arg dbq.SetOrgLLMKeyParams) error
	GetOrgLLM(ctx context.Context, orgID uuid.UUID) (dbq.GetOrgLLMRow, error)
	GetMemberRole(ctx context.Context, arg dbq.GetMemberRoleParams) (dbq.GetMemberRoleRow, error)
	DisabledMembers(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error)
	DisableMembership(ctx context.Context, arg dbq.DisableMembershipParams) error
	EnableMembership(ctx context.Context, arg dbq.EnableMembershipParams) (int64, error)
	GetCLISessionRole(ctx context.Context, arg dbq.GetCLISessionRoleParams) (dbq.GetCLISessionRoleRow, error)
	ListCLISessions(ctx context.Context, arg dbq.ListCLISessionsParams) ([]dbq.ListCLISessionsRow, error)
	RevokeCLISession(ctx context.Context, arg dbq.RevokeCLISessionParams) (int64, error)
	RevokeUserCLISessions(ctx context.Context, arg dbq.RevokeUserCLISessionsParams) ([]uuid.UUID, error)
	GetOrgCA(ctx context.Context, arg dbq.GetOrgCAParams) (dbq.GetOrgCARow, error)
	InsertOrgCA(ctx context.Context, arg dbq.InsertOrgCAParams) error
	GetHostCAKeys(ctx context.Context, orgID uuid.UUID) (dbq.GetHostCAKeysRow, error)
	ListOrgCAs(ctx context.Context, orgID uuid.UUID) ([]dbq.OrgCa, error)
	LockOrgCA(ctx context.Context, arg dbq.LockOrgCAParams) (dbq.OrgCa, error)
	StartOrgCARotation(ctx context.Context, arg dbq.StartOrgCARotationParams) (dbq.OrgCa, error)
	FinishOrgCARotation(ctx context.Context, arg dbq.FinishOrgCARotationParams) (dbq.OrgCa, error)
	HostsPendingRotation(ctx context.Context, arg dbq.HostsPendingRotationParams) (int64, error)
	KeyStoreInUse(ctx context.Context, arg dbq.KeyStoreInUseParams) (bool, error)
	IsFirstOrganization(ctx context.Context, orgID uuid.UUID) (bool, error)
	TargetCertSession(ctx context.Context, arg dbq.TargetCertSessionParams) (dbq.TargetCertSessionRow, error)
	LookupCertUser(ctx context.Context, arg dbq.LookupCertUserParams) (dbq.LookupCertUserRow, error)
	DeleteOldMFAChallenges(ctx context.Context, olderSecs float64) (int64, error)
	DeleteOldMFAVerifications(ctx context.Context, olderSecs float64) (int64, error)
	UpsertTOTPSecret(ctx context.Context, arg dbq.UpsertTOTPSecretParams) (int64, error)
	ConfirmTOTPSecret(ctx context.Context, userID uuid.UUID) (int64, error)
	GetTOTPSecret(ctx context.Context, userID uuid.UUID) (dbq.GetTOTPSecretRow, error)
	UseTOTPStep(ctx context.Context, arg dbq.UseTOTPStepParams) (int64, error)
	DeleteTOTPSecret(ctx context.Context, userID uuid.UUID) (int64, error)
	DeleteRecoveryCodes(ctx context.Context, userID uuid.UUID) (int64, error)
	InsertRecoveryCodes(ctx context.Context, arg dbq.InsertRecoveryCodesParams) error
	UseRecoveryCode(ctx context.Context, arg dbq.UseRecoveryCodeParams) (int64, error)
	DeleteWebAuthnCredential(ctx context.Context, arg dbq.DeleteWebAuthnCredentialParams) (int64, error)
	HasFactor(ctx context.Context, userID uuid.UUID) (bool, error)
	GetTOTPFactor(ctx context.Context, userID uuid.UUID) (time.Time, error)
	GetRecoveryFactor(ctx context.Context, userID uuid.UUID) (dbq.GetRecoveryFactorRow, error)
	ListWebAuthnFactors(ctx context.Context, userID uuid.UUID) ([]dbq.ListWebAuthnFactorsRow, error)
	GetRequireMFA(ctx context.Context, orgID uuid.UUID) (string, error)
	ListWebAuthnCredentials(ctx context.Context, userID uuid.UUID) ([]dbq.ListWebAuthnCredentialsRow, error)
	CreateWebAuthnCredential(ctx context.Context, arg dbq.CreateWebAuthnCredentialParams) (dbq.CreateWebAuthnCredentialRow, error)
	UseWebAuthnCredential(ctx context.Context, arg dbq.UseWebAuthnCredentialParams) (int64, error)
	MFADeviceLocked(ctx context.Context, arg dbq.MFADeviceLockedParams) (bool, error)
	DeleteStaleCeremonies(ctx context.Context, userID uuid.UUID) error
	CreateCeremony(ctx context.Context, arg dbq.CreateCeremonyParams) error
	UseCeremony(ctx context.Context, arg dbq.UseCeremonyParams) ([]byte, error)
	GetLoginFactors(ctx context.Context, userID uuid.UUID) (dbq.GetLoginFactorsRow, error)
	GetMFALoginToken(ctx context.Context, tokenHash []byte) (dbq.GetMFALoginTokenRow, error)
	SetSessionMFA(ctx context.Context, tokenHash []byte) (uuid.UUID, error)
	SetSessionMFAByID(ctx context.Context, arg dbq.SetSessionMFAByIDParams) error
	CreateMFAVerification(ctx context.Context, arg dbq.CreateMFAVerificationParams) error
	CreateMFAChallenge(ctx context.Context, arg dbq.CreateMFAChallengeParams) (dbq.CreateMFAChallengeRow, error)
	GetUserMFAChallenge(ctx context.Context, arg dbq.GetUserMFAChallengeParams) (dbq.GetUserMFAChallengeRow, error)
	GetInstanceMFAChallenge(ctx context.Context, arg dbq.GetInstanceMFAChallengeParams) (dbq.GetInstanceMFAChallengeRow, error)
	ConfirmMFAChallenge(ctx context.Context, arg dbq.ConfirmMFAChallengeParams) (dbq.ConfirmMFAChallengeRow, error)
	DenyMFAChallenge(ctx context.Context, arg dbq.DenyMFAChallengeParams) error
	MFAChallengeStatus(ctx context.Context, arg dbq.MFAChallengeStatusParams) (string, error)
	ListConfirmedMFAChallenges(ctx context.Context, arg dbq.ListConfirmedMFAChallengesParams) ([]uuid.UUID, error)
	NotifyMFAConfirmed(ctx context.Context, payload string) error
	LastMFAVerification(ctx context.Context, arg dbq.LastMFAVerificationParams) (dbq.LastMFAVerificationRow, error)
	GetMemberByEmail(ctx context.Context, arg dbq.GetMemberByEmailParams) (uuid.UUID, error)
	LoginTaken(ctx context.Context, login string) (bool, error)
	SetExternalRole(ctx context.Context, arg dbq.SetExternalRoleParams) (string, error)
	AddExternalTeams(ctx context.Context, arg dbq.AddExternalTeamsParams) ([]uuid.UUID, error)
	RemoveExternalTeams(ctx context.Context, arg dbq.RemoveExternalTeamsParams) ([]uuid.UUID, error)
	ListEnabledIdPs(ctx context.Context) ([]dbq.ListEnabledIdPsRow, error)
	DeleteOrgUserSessions(ctx context.Context, arg dbq.DeleteOrgUserSessionsParams) (int64, error)
	RevokeOrgUserCLISessions(ctx context.Context, arg dbq.RevokeOrgUserCLISessionsParams) ([]uuid.UUID, error)
}
