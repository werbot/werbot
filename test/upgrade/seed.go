//go:build upgrade

package upgrade

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	tcpv1 "github.com/werbot/werbot/gen/werbot/connector/tcp/v1"
	udpv1 "github.com/werbot/werbot/gen/werbot/connector/udp/v1"
	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Seed through the beta API. Requests set only fields of
// v0.2.0:proto/werbot/v1 (preflight 26: G6), so any beta since stage 16 takes them.

const memberPassword = "upgrade-member-42" // test-only

// seed is what TestUpgradeFromBeta checks after the upgrade.
type seed struct {
	key       gossh.Signer
	hostKey   gossh.PublicKey   // pool host key of the standalone gateway, pinned at the first handshake
	poolID    string            // the standalone gateway's pool "edge"
	resources map[string]string // name -> id: web (ssh), db (tcp), dns (udp)
	sessionID string            // the recorded SSH session through the beta gateway
	audit     []string          // ids of the resource.* audit events
}

// seedBeta fills the running beta: owner alice, members bob (admin) and carol
// (member), alice's SSH key, pool edge with the standalone gateway, ssh/tcp/udp
// resources with labels and bindings, an approval policy and a grant, a command
// rule, a class rule, a custom Cedar policy, a lock, an OIDC provider, an agent
// with limits and one recorded SSH session.
func (s *stand) seedBeta(t *testing.T, beta string) *seed {
	t.Helper()
	ctx := t.Context()
	anon := s.api(t, "")
	_, err := anon.Auth.Setup(ctx, connect.NewRequest(&werbotv1.SetupRequest{
		Email: "alice@example.com", Login: "alice", Name: "Alice", Password: alicePassword, OrganizationName: "Upgrade",
	}))
	require.NoError(t, err)
	alice := s.login(t, "alice@example.com", alicePassword)
	s.invite(t, alice, "bob@example.com", werbotv1.Role_ROLE_ADMIN)
	carol := s.invite(t, alice, "carol@example.com", werbotv1.Role_ROLE_MEMBER)

	sd := &seed{resources: map[string]string{}}
	sd.key = addKey(t, alice)
	sd.poolID = s.startGateway(t, alice)
	waitInstance(t, alice, sd.poolID, beta)
	sd.resources["web"] = createResource(t, alice, "web", "ssh", sd.poolID, map[string]string{"env": "prod"},
		&sshv1.Config{Host: "sshtarget", Port: 2222, Login: "werbot"}, targetPassword)
	sd.resources["db"] = createResource(t, alice, "db", "tcp", sd.poolID, map[string]string{"env": "dev"},
		&tcpv1.Config{Host: "postgres", Ports: []*connectorv1.PortRange{{Port: 5432}}}, "")
	sd.resources["dns"] = createResource(t, alice, "dns", "udp", sd.poolID, map[string]string{"team": "net"},
		&udpv1.Config{Host: "sshtarget", Ports: []*connectorv1.PortRange{{Port: 53}}}, "")
	me, err := alice.Auth.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	bind(t, alice, me.Msg.GetUser().GetId(), sd.resources["web"])
	addRules(t, alice, sd)
	grant(t, alice, carol, sd.resources["db"])
	addIdentity(t, alice)

	s.sshID(t, sd)
	sd.sessionID = waitVerified(t, alice, sd.resources["web"])
	sd.audit = auditIDs(t, alice)
	return sd
}

// invite invites email with role as alice, accepts the invitation (login: the
// local part of email) and returns the API on the member's session. The token
// comes from the sealed invite email in river_job.
func (s *stand) invite(t *testing.T, alice api, email string, role werbotv1.Role) api {
	t.Helper()
	_, err := alice.Members.InviteMember(t.Context(), connect.NewRequest(&werbotv1.InviteMemberRequest{Email: email, Role: role}))
	require.NoError(t, err)
	var args struct {
		SealedData []byte `json:"sealed_data"`
		KeyID      string `json:"key_id"`
	}
	row := s.psql(t, `SELECT args FROM river_job WHERE kind = 'send_email' AND args->>'template' = 'invite'
		AND args->>'to' = '`+email+`' ORDER BY id DESC LIMIT 1`) // fixed test address
	require.NoError(t, json.Unmarshal([]byte(row), &args))
	key, err := base64.StdEncoding.DecodeString(secretKey)
	require.NoError(t, err)
	box, err := secretbox.New(key, nil)
	require.NoError(t, err)
	plain, err := box.Open(args.SealedData, args.KeyID)
	require.NoError(t, err)
	var data map[string]string
	require.NoError(t, json.Unmarshal(plain, &data))
	login, _, _ := strings.Cut(email, "@")
	_, err = s.api(t, "").Members.AcceptInvite(t.Context(), connect.NewRequest(&werbotv1.AcceptInviteRequest{
		Token: path.Base(data["url"]), Login: login, Name: login, Password: memberPassword, // <web url>/invite/<token>
	}))
	require.NoError(t, err)
	return s.login(t, email, memberPassword)
}

// addKey registers a fresh ed25519 key for alice.
func addKey(t *testing.T, alice api) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	_, err = alice.SSHKeys.AddSSHKey(t.Context(), connect.NewRequest(&werbotv1.AddSSHKeyRequest{
		Name: "alice", PublicKey: string(gossh.MarshalAuthorizedKey(key.PublicKey())),
	}))
	require.NoError(t, err)
	return key
}

// startGateway creates pool edge with a one-use join token and starts the
// standalone gateway and the SSH target; it returns the pool id.
func (s *stand) startGateway(t *testing.T, alice api) string {
	t.Helper()
	gw, err := alice.Gateways.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	pool := gw.Msg.GetGateway().GetId()
	tok, err := alice.Gateways.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{
		GatewayId: pool, MaxUses: 1, ExpiresIn: durationpb.New(time.Hour),
	}))
	require.NoError(t, err)
	s.env["JOIN_TOKEN"] = tok.Msg.GetToken()
	s.run(t, "up", "-d", "gateway", "sshtarget")
	return pool
}

// createResource creates a resource of typ on pool; a non-empty password becomes its credential.
func createResource(t *testing.T, alice api, name, typ, pool string, labels map[string]string, cfg proto.Message, password string) string {
	t.Helper()
	anyCfg, err := anypb.New(cfg)
	require.NoError(t, err)
	res, err := alice.Resources.CreateResource(t.Context(), connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: name, Type: typ, GatewayId: pool, Config: anyCfg, Labels: labels,
	}))
	require.NoError(t, err, "create %s", name)
	id := res.Msg.GetResource().GetId()
	if password != "" {
		_, err = alice.Resources.SetCredential(t.Context(), connect.NewRequest(&werbotv1.SetCredentialRequest{
			ResourceId: id, Kind: "password", Value: []byte(password),
		}))
		require.NoError(t, err, "credential of %s", name)
	}
	return id
}

// bind binds user to resource.
func bind(t *testing.T, a api, user, resource string) {
	t.Helper()
	_, err := a.Access.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: user, ResourceId: resource,
	}))
	require.NoError(t, err)
}

// addRules adds the policy objects; none of them refuses alice's `id` on web.
func addRules(t *testing.T, alice api, sd *seed) {
	t.Helper()
	ctx := t.Context()
	_, err := alice.Approvals.CreateApprovalPolicy(ctx, connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{
		Name: "db-requests", Mode: "manual", MaxDuration: durationpb.New(time.Hour),
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{sd.resources["db"]}},
		Requesters:       &werbotv1.Subjects{AllUsers: true},
	}))
	require.NoError(t, err)
	_, err = alice.Policy.CreateCommandRule(ctx, connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "web-destructive", Subjects: &werbotv1.Subjects{AllUsers: true}, Classes: []string{"destructive"}, Effect: "approval",
		ResourceSelector: &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}},
	}))
	require.NoError(t, err)
	_, err = alice.Policy.CreateClassRule(ctx, connect.NewRequest(&werbotv1.CreateClassRuleRequest{
		Pattern: "deploy-tool", Classes: []string{"write"},
	}))
	require.NoError(t, err)
	_, err = alice.Policy.CreateCustomPolicy(ctx, connect.NewRequest(&werbotv1.CreateCustomPolicyRequest{
		Name: "prod-writes", Enabled: true, Cedar: `@message("Production changes need an approval")
@obligation("approval")
forbid (principal, action == Werbot::Action::"ssh.exec", resource)
when { resource.hasTag("env") && resource.getTag("env") == "prod" && context.classes.containsAny(["write", "destructive"]) }
unless { context.approval_granted };`,
	}))
	require.NoError(t, err)
	_, err = alice.Locks.CreateLock(ctx, connect.NewRequest(&werbotv1.CreateLockRequest{
		TargetType: "resource", TargetId: sd.resources["dns"], Reason: "upgrade seed",
	}))
	require.NoError(t, err)
}

// grant has carol ask for resource and alice approve it.
func grant(t *testing.T, alice, carol api, resource string) {
	t.Helper()
	req, err := carol.Requests.CreateRequest(t.Context(), connect.NewRequest(&werbotv1.CreateRequestRequest{
		ResourceId: resource, Duration: durationpb.New(time.Hour), Reason: "upgrade seed",
	}))
	require.NoError(t, err)
	_, err = alice.Requests.Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: req.Msg.GetRequest().GetId()}))
	require.NoError(t, err)
}

// addIdentity adds a disabled OIDC provider (never signed in to) and an agent with limits.
func addIdentity(t *testing.T, alice api) {
	t.Helper()
	_, err := alice.IDPs.CreateIdentityProvider(t.Context(), connect.NewRequest(&werbotv1.CreateIdentityProviderRequest{
		Name: "corp", Issuer: "https://idp.example.com", ClientId: "werbot", ClientSecret: "upgrade-client-secret",
	}))
	require.NoError(t, err)
	_, err = alice.Agents.CreateAgent(t.Context(), connect.NewRequest(&werbotv1.CreateAgentRequest{
		Name: "deploy-bot", Limits: &werbotv1.AgentLimits{MaxActions: 50, MaxDuration: durationpb.New(30 * time.Minute), MaxConcurrent: 2},
	}))
	require.NoError(t, err)
}

// auditIDs lists the ids of the resource.* audit events.
func auditIDs(t testing.TB, a api) []string {
	t.Helper()
	res, err := a.Audit.ListEvents(context.Background(), connect.NewRequest(&werbotv1.ListEventsRequest{Action: "resource", PageSize: 200}))
	require.NoError(t, err)
	var ids []string
	for _, e := range res.Msg.GetEvents() {
		ids = append(ids, e.GetId())
	}
	require.NotEmpty(t, ids, "no resource.* audit events")
	return ids
}

// waitVerified waits until a session of resource has a recording that
// verifies and returns its id (the upload runs after the session ends).
func waitVerified(t testing.TB, a api, resource string) string {
	t.Helper()
	var id string
	require.NoError(t, poll(uploadDrain, func(ctx context.Context) error {
		res, err := a.Sessions.ListSessions(ctx, connect.NewRequest(&werbotv1.ListSessionsRequest{ResourceId: resource}))
		if err != nil {
			return err
		}
		for _, s := range res.Msg.GetSessions() {
			v, err := a.Sessions.VerifyRecording(ctx, connect.NewRequest(&werbotv1.VerifyRecordingRequest{SessionId: s.GetId()}))
			if err == nil && v.Msg.GetVerified() {
				id = s.GetId()
				return nil
			}
		}
		return errors.New("no verified recording yet")
	}))
	return id
}
