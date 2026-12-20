package tenancy

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Identity: sign-in, members, teams, settings, SSH keys, CLI sessions and
// identity providers. Methods before a session are public; the rest run as
// A's owner unless the object is a member's (SSH keys).
func init() {
	public("AuthService", "no session", "GetSetupState", "Setup", "Login", "RequestPasswordReset", "ResetPassword",
		"CompleteMFA", "LoginExternal")
	public("AuthService", "instance-wide until stage 43", "ListIdentityProviders")
	autos("AuthService", "GetSession", "Logout")
	public("SystemService", "no session", "GetVersion", "ListCountries", "GetClientIP")
	autos("SystemService", "GetFeatures")
	Case("/werbot.v1.LicenseService/DeleteLicense", licenseOnly(""))
	Case("/werbot.v1.LicenseService/GetLicense", licenseOnly(""))
	Case("/werbot.v1.LicenseService/SetLicense", licenseOnly(`{"token": "x"}`))

	public("MemberService", "invite token", "AcceptInvite")
	autos("MemberService", "ListMembers", "ReactivateMember", "RemoveMember")
	member("InviteMember", spec{tmpl: func(testing.TB, Env, werbottest.Tenant) string {
		return `{"email": "` + uuid.NewString() + `@example.com", "role": "ROLE_MEMBER"}`
	}})
	member("UpdateMemberRole", spec{tmpl: fixed(`{"role": "ROLE_ADMIN"}`)})

	autos("TeamService", "DeleteTeam", "ListTeams", "RemoveTeamMember")
	team("CreateTeam", spec{tmpl: randomName})
	team("RenameTeam", spec{tmpl: randomName})
	// The member is in the team already: the admin joins it.
	team("AddTeamMember", spec{seed: func(_ testing.TB, _ Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
		return map[string]uuid.UUID{"TeamService.AddTeamMember.user_id": tn.Admin}
	}})

	// Each tenant's LLM model is its name: an answer with B's settings names B.
	Case("/werbot.v1.SettingsService/GetSettings", spec{seed: namedModel}.run)
	Case("/werbot.v1.SettingsService/UpdateSettings",
		spec{tmpl: fixed(`{"settings": {"cliSessionTtl": "7200s"}, "updateMask": "cliSessionTtl"}`)}.run)

	autos("CLISessionService", "ListCLISessions", "RevokeCLISession")

	// The fixture's SSH key is the member's: the member manages it.
	sshKey("AddSSHKey", spec{tmpl: func(t testing.TB, _ Env, _ werbottest.Tenant) string {
		return `{"publicKey": "` + newPublicKey(t) + `"}`
	}})
	sshKey("DeleteSSHKey", spec{as: asMember})
	sshKey("ListSSHKeys", spec{as: asMember})
	sshKey("UpdateSSHKey", spec{as: asMember, tmpl: randomName})

	autos("IdentityProviderService", "DeleteIdentityProvider", "GetIdentityProvider", "ListIdentityProviders")
	// A claim mapping names a team: B's in the attack.
	const idp = `"issuer": "https://idp.example.test", "clientId": "tenancy", "clientSecret": "secret",
		"claimsMapping": [{"claim": "groups", "regex": "admins", "teamId": ""}]`
	Case("/werbot.v1.IdentityProviderService/CreateIdentityProvider", spec{tmpl: func(testing.TB, Env, werbottest.Tenant) string {
		return `{"name": "` + uuid.NewString()[:8] + `", ` + idp + `}`
	}}.run)
	Case("/werbot.v1.IdentityProviderService/UpdateIdentityProvider", spec{tmpl: func(testing.TB, Env, werbottest.Tenant) string {
		return `{"name": "` + uuid.NewString()[:8] + `", "enabled": true, ` + idp + `}`
	}}.run)
}

func member(method string, s spec) { Case("/werbot.v1.MemberService/"+method, s.run) }
func team(method string, s spec)   { Case("/werbot.v1.TeamService/"+method, s.run) }
func sshKey(method string, s spec) { Case("/werbot.v1.SSHKeyService/"+method, s.run) }

// namedModel sets tn's LLM model to tn's name.
func namedModel(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	_, err := e.Srv.Pool.Exec(t.Context(), "UPDATE org_setting SET llm_model = $1 WHERE org_id = $2", tn.Name, tn.ID)
	require.NoError(t, err)
	return nil
}

// randomName is a template with a new name on each side.
func randomName(testing.TB, Env, werbottest.Tenant) string {
	return `{"name": "` + uuid.NewString()[:8] + `"}`
}

// newPublicKey is a new ed25519 key in authorized_keys format.
func newPublicKey(t testing.TB) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}
