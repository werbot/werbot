//go:build upgrade

package upgrade

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
	"github.com/werbot/werbot/test/internal/p3stand"
)

const secondPassword = "second-password" // test-only

// secrets is a stand whose organizations hold a stored secret of every kind.
type secrets struct {
	st *stand
	sd *seed
	f  *fakes
	// cookie is alice's session from before the upgrade, used on every server:
	// signing in for each call would pass 10 logins a minute on a fast host.
	cookie string

	idp  string // id of the identity provider carol signs in with
	jira string // id of the mcp resource of alice's upstream token
	sink string // id of the audit sink of the first organization
	// secrets of both sinks, and a line of the private key of the resource keyed
	hookSecret, hook2Secret, keyLine string
	local                            string // id of the pool of the built-in gateways
	localSD                          *seed  // sd with the host key of that pool
	totp                             string // bob's TOTP secret
	totpStep                         int64  // the period of his last code: each one is good once
	carol                            cliTokens
	second                           string            // id of the second organization, owner dave
	hostKeys                         map[string]string // of every pool, by its id
}

// seedSecrets adds to the seeded stand, through the API of the old release:
// resources on pool edge with a private key, an ssh_ca credential and a
// reference into OpenBao, an mcp resource with alice's upstream token, a
// resource on the pool of the built-in gateways, a workload CA, a user CA in
// rotation, an LLM key, an identity provider carol signs in with, an audit
// sink, bob's TOTP, and a second organization.
func (s *stand) seedSecrets(t *testing.T, sd *seed, f *fakes) *secrets {
	t.Helper()
	x := &secrets{st: s, sd: sd, f: f, cookie: s.session(t, "werbot", "alice@example.com", alicePassword)}
	alice := s.api(t, x.cookie)
	me := userID(t, alice)
	add := func(name, pool string, cfg *sshv1.Config, cred *werbotv1.SetCredentialRequest) {
		cred.ResourceId = createResource(t, alice, name, "ssh", pool, nil, cfg, "")
		setCredential(t, alice, cred)
		bind(t, alice, me, cred.ResourceId)
	}
	target := &sshv1.Config{Host: "sshtarget", Port: 2222, Login: "werbot"}
	caTarget := &sshv1.Config{Host: "catarget", Port: 22, Login: "alice"}
	targetKey := f.targetKey(t)
	x.keyLine = strings.Split(string(targetKey), "\n")[2]
	add("keyed", sd.poolID, caTarget, &werbotv1.SetCredentialRequest{Kind: "private_key", Value: targetKey})
	add("certified", sd.poolID, caTarget, &werbotv1.SetCredentialRequest{Kind: "ssh_ca"})
	f.write(t, "target_ca.pub", caKey(t, alice, "target")+"\n")
	s.run(t, "up", "-d", "--build", "catarget")
	s.addStore(t, alice, sd.poolID)
	add("vaulted", sd.poolID, target, &werbotv1.SetCredentialRequest{Kind: "password", Ref: "vault://bao/secret/werbot/ssh#password"})
	x.local = poolNamed(t, alice, "local")
	add("inner", x.local, target, &werbotv1.SetCredentialRequest{Kind: "password", Value: []byte(targetPassword)})
	inner := *sd
	inner.hostKey = nil
	x.localSD = &inner

	x.jira = createResource(t, alice, "jira", "mcp", sd.poolID, nil,
		&mcpv1.Config{Url: "https://" + mcpHost + "/mcp", AuthMode: "oauth", CaPem: f.ca, TrustAnnotations: true}, "")
	bind(t, alice, me, x.jira)
	res, err := alice.MCP.Connect(t.Context(), connect.NewRequest(&werbotv1.ConnectRequest{ResourceId: x.jira}))
	require.NoError(t, err)
	page, _ := s.browser(t, f, "werbot", x.cookie).visit(t, res.Msg.GetAuthorizeUrl())
	require.Equal(t, "jira", page.Query().Get("mcp_connected"), "upstream sign-in ended at %s", page)

	_, err = alice.Stores.GetWorkloadIdentity(t.Context(), connect.NewRequest(&werbotv1.GetWorkloadIdentityRequest{}))
	require.NoError(t, err) // creates the workload CA
	_, err = alice.CAs.StartRotation(t.Context(), connect.NewRequest(&werbotv1.StartRotationRequest{Purpose: "user"}))
	require.NoError(t, err)
	_, err = alice.Settings.UpdateSettings(t.Context(), connect.NewRequest(&werbotv1.UpdateSettingsRequest{
		Settings:   &werbotv1.OrgSettings{LlmBaseUrl: "https://" + llmHost + "/v1", LlmModel: "fake", LlmApiKey: llmKey},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"llm_base_url", "llm_model", "llm_api_key"}},
	}))
	require.NoError(t, err)
	x.sink, x.hookSecret = addSink(t, alice, f, hookHost, f.hook)
	x.addProvider(t, alice)
	x.addTOTP(t)
	x.addSecond(t, alice)
	x.hostKeys = x.poolKeys(t)
	return x
}

func userID(t *testing.T, a api) string {
	t.Helper()
	res, err := a.Auth.GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	return res.Msg.GetUser().GetId()
}

// targetKey is a new private key (OpenSSH PEM) that catarget lets in.
func (f *fakes) targetKey(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	signer, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	f.write(t, "authorized_keys", string(gossh.MarshalAuthorizedKey(signer.PublicKey())))
	return pem.EncodeToMemory(block)
}

// caKey is the current public key of the CA of purpose.
func caKey(t *testing.T, a api, purpose string) string {
	t.Helper()
	res, err := a.CAs.ListCAs(t.Context(), connect.NewRequest(&werbotv1.ListCAsRequest{}))
	require.NoError(t, err)
	for _, ca := range res.Msg.GetCas() {
		if ca.GetPurpose() == purpose {
			return ca.GetPublicKey()
		}
	}
	t.Fatalf("no %s CA", purpose)
	return ""
}

// poolNamed waits for the pool name: the built-in gateway makes its own a
// few seconds after the setup.
func poolNamed(t *testing.T, a api, name string) (id string) {
	t.Helper()
	require.NoError(t, Poll(startMax, func(ctx context.Context) error {
		res, err := a.Gateways.ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
		if err != nil {
			return err
		}
		for _, g := range res.Msg.GetGateways() {
			if g.GetName() == name && g.GetOnline() {
				id = g.GetId()
				return nil
			}
		}
		return errors.New("no online pool " + name)
	}))
	return id
}

// addStore starts OpenBao with the SSH password of sshtarget and offers it
// to pool as the secret store bao, which logs in with a stored secret_id.
func (s *stand) addStore(t *testing.T, a api, pool string) {
	t.Helper()
	s.run(t, "up", "-d", "--wait", "openbao")
	bao := func(stdin string, args ...string) string {
		var out strings.Builder
		require.NoError(t, s.compose(t.Context(), strings.NewReader(stdin), &out, append([]string{"exec", "-T", "openbao", "bao"}, args...)...))
		return strings.TrimSpace(out.String())
	}
	bao("", "kv", "put", "-mount=secret", "werbot/ssh", "password="+targetPassword)
	bao(`path "secret/data/werbot/*" { capabilities = ["read"] }
path "sys/internal/ui/mounts/secret" { capabilities = ["read"] }`, "policy", "write", "werbot-read", "-")
	bao("", "auth", "enable", "approle")
	bao("", "write", "auth/approle/role/werbot", "secret_id_num_uses=0", "token_ttl=1h", "token_policies=werbot-read")
	_, err := a.Stores.CreateSecretStore(t.Context(), connect.NewRequest(&werbotv1.CreateSecretStoreRequest{
		Name: "bao", Address: "http://openbao:8200", KvMounts: map[string]int32{"secret": 2}, PoolIds: []string{pool}, AuthMethod: "approle",
		AuthConfig: map[string]string{"role_id": bao("", "read", "-field=role_id", "auth/approle/role/werbot/role-id")},
		AuthSecret: bao("", "write", "-f", "-field=secret_id", "auth/approle/role/werbot/secret-id"),
	}))
	require.NoError(t, err)
}

// addSink creates a webhook sink to host, whose signature hook checks, and returns its id and its secret.
func addSink(t *testing.T, a api, f *fakes, host string, hook *p3stand.Receiver) (id, secret string) {
	t.Helper()
	res, err := a.Sinks.Create(t.Context(), connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{Sink: &werbotv1.AuditSink{
		Name: "siem", Kind: "webhook", Format: "ocsf", Categories: []string{"audit"}, Enabled: true,
		Config: &werbotv1.AuditSinkConfig{Url: "https://" + host + "/hook", CaPem: f.ca},
	}}))
	require.NoError(t, err)
	require.NotEmpty(t, res.Msg.GetSecret())
	hook.SetSecret(res.Msg.GetSecret())
	return res.Msg.GetSink().GetId(), res.Msg.GetSecret()
}

// addProvider adds the identity provider of the fakes and signs carol in with it.
func (x *secrets) addProvider(t *testing.T, a api) {
	t.Helper()
	x.f.idp.SetUser("carol-at-idp", map[string]any{"email": "carol@example.com", "email_verified": true})
	res, err := a.IDPs.CreateIdentityProvider(t.Context(), connect.NewRequest(&werbotv1.CreateIdentityProviderRequest{
		Name: "fake", Issuer: "https://" + idpHost, ClientId: oidctest.ClientID, ClientSecret: oidctest.ClientSecret, Enabled: true,
	}))
	require.NoError(t, err)
	x.idp = res.Msg.GetIdentityProvider().GetId()
	cookie, page := x.st.signIn(t, x.f, "werbot", x.idp)
	require.NotEmpty(t, cookie, "sign-in ended at %s", page)
	x.carol = deviceLogin(t, "http://"+x.st.addr(t, "werbot", 8080), cookie)
	require.NotEmpty(t, x.carol.RefreshToken)
}

// addTOTP gives bob a second factor.
func (x *secrets) addTOTP(t *testing.T) {
	t.Helper()
	bob := x.st.login(t, "bob@example.com", memberPassword)
	res, err := bob.MFA.EnrollTOTP(t.Context(), connect.NewRequest(&werbotv1.EnrollTOTPRequest{}))
	require.NoError(t, err)
	x.totp = res.Msg.GetSecret()
	_, err = bob.MFA.ConfirmTOTP(t.Context(), connect.NewRequest(&werbotv1.ConfirmTOTPRequest{Code: x.code(t)}))
	require.NoError(t, err)
}

// addSecond makes a second organization, owned by dave. The old release has no
// API for that, so its rows are written as its setup writes them; everything
// in it comes from the API: a pool, a resource with a password and a sink.
func (x *secrets) addSecond(t *testing.T, alice api) {
	t.Helper()
	x.st.invite(t, alice, "dave@example.com", werbotv1.Role_ROLE_MEMBER)
	x.st.psql(t, `WITH o AS (INSERT INTO organization (name) VALUES ('Second') RETURNING id), s AS (INSERT INTO org_setting (org_id) SELECT id FROM o)
		INSERT INTO membership (org_id, user_id, role) SELECT o.id, u.id, 'owner' FROM o, users u WHERE u.login = 'dave'`)
	x.second = x.st.psql(t, "SELECT id FROM organization WHERE name = 'Second'")
	x.st.psql(t, "DELETE FROM membership USING users u WHERE u.id = user_id AND u.login = 'dave' AND org_id <> '"+x.second+"'")
	dave := x.st.login(t, "dave@example.com", memberPassword)
	pool, err := dave.Gateways.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "second"}))
	require.NoError(t, err)
	createResource(t, dave, "box", "ssh", pool.Msg.GetGateway().GetId(), nil, &sshv1.Config{Host: "sshtarget", Port: 2222, Login: "werbot"}, secondPassword)
	_, x.hook2Secret = addSink(t, dave, x.f, hook2Host, x.f.hook2)
}
