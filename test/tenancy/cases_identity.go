package tenancy

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/reflect/protoreflect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Identity: sign-in, members, teams, settings, SSH keys, CLI sessions and
// identity providers. Methods before a session are public; the rest run as
// A's owner unless the object is a member's (SSH keys).
func init() {
	public("AuthService", "no session", "GetSetupState", "Setup", "StartLogin", "Login", "RequestPasswordReset", "ResetPassword",
		"CompleteMFA", "LoginExternal")
	public("AuthService", "email change token", "ConfirmEmailChange")
	autos("AuthService", "GetSession", "ListIdentityProviders", "Logout")
	Case("/werbot.v1.AuthService/ListMyOrganizations", spec{answer: func(t testing.TB, e Env, body string) {
		assert.Contains(t, body, e.A.ID.String(), "control: A")
	}}.run)
	Case("/werbot.v1.AuthService/SwitchOrganization", switchOrganization)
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

// switchOrganization: B is NotFound to A's owner, whose session goes on and
// opens another organization of theirs.
func switchOrganization(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	own := e.Srv.NewOrg(t, "own")
	_, err := e.Srv.Pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", own.ID, e.A.Owner)
	require.NoError(t, err)
	spec{seed: func(_ testing.TB, e Env, _ werbottest.Tenant, isB bool) map[string]uuid.UUID {
		if isB {
			return map[string]uuid.UUID{"org_id": e.B.ID}
		}
		return map[string]uuid.UUID{"org_id": own.ID}
	}}.run(t, e, m)

	hc := e.Srv.ClientAs(t, e.A, e.A.Owner)
	got := call(t, e.Srv, probe{as: func(testing.TB) *http.Client { return hc }}, m, request(t, m, "", map[string]uuid.UUID{"org_id": e.B.ID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(got.err))
	s, err := werbotv1connect.NewAuthServiceClient(hc, e.Srv.URL).GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err, "the session goes on")
	assert.Equal(t, e.A.ID.String(), s.Msg.GetOrganization().GetId())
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
