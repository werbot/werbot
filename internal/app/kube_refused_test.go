package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/emptypb"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// A custom policy that permits agents does not open a cluster to them: the
// connector refuses the agent on the https front and over werbot connect.
func TestAgentRefused(t *testing.T) {
	k := startKube(t)
	k.kubeToken(t)
	c, _, err := k.dial(k.gwSSH, "alice+prod", k.key)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	require.Equal(t, http.StatusOK, k.podsOver(t, c).StatusCode, "positive control: the person over a stream")
	assert.Equal(t, "werbot:alice", k.lastSeen(t).User)

	k.customPolicy(t, "agents-on-clusters", `permit (principal is Werbot::Agent, action == Werbot::Action::"kubernetes.connect", resource);`)
	// Each entrance is an instance of its own: one that has "later" has the policy.
	// Asking as the agent would pause its run.
	k.createResource(t, k.gatewayID, "later", tokenType, &emptypb.Empty{}, "", true)
	k.resourceReady(t, "later")
	require.Eventually(t, func() bool {
		return do(t, k.browser(t, 0, nil), http.MethodGet, "https://later."+e2eAppsDomain+"/", nil).StatusCode != http.StatusNotFound
	}, settle, 50*time.Millisecond)
	access, err := k.profile.Token(context.Background())
	require.NoError(t, err)
	r := &agentRig{base: k.url, token: access}
	run := r.runToken(t, "e2e")
	agent, _, err := k.dial(k.gwSSH, "alice+prod", r.certSigner(t, run))
	require.NoError(t, err)
	defer agent.Close() //nolint:errcheck // test client
	before := len(k.sessionRequests())
	for name, res := range map[string]reply{"https front": k.get(t, http.Header{httpsfront.TokenHeader: {run}}), "stream": k.podsOver(t, agent)} {
		assert.Equal(t, http.StatusForbidden, res.StatusCode, name)
		var st struct{ Kind, Message, Reason string }
		require.NoError(t, json.Unmarshal([]byte(res.Body), &st), name)
		assert.Equal(t, "Status", st.Kind, name)
		assert.Equal(t, "Forbidden", st.Reason, name)
		assert.Equal(t, "werbot: agents cannot use kubernetes resources yet", st.Message, name)
	}
	assert.Len(t, k.sessionRequests(), before)
	for _, seen := range k.sessionRequests() {
		assert.Equal(t, "werbot:alice", seen.User)
	}
	assert.Equal(t, 2, k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND agent_run_id IS NOT NULL", k.prod), "both sessions are the agent's")
}

// Neither the token of the kubeconfig nor the app token is in a log of the
// gateway, an audit event, a recording or a session, also when the cluster
// cannot be reached.
func TestKubeCredentialsNeverLogged(t *testing.T) {
	k := startKube(t)
	token := k.kubeToken(t)
	logs := &syncBuffer{}
	k.runLoggedFront(t, logs)
	c := k.browser(t, 1, nil)
	h := http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/json"}}
	require.Eventually(t, func() bool { return do(t, c, http.MethodGet, kubeHost+kubePods, h).StatusCode == http.StatusOK }, settle, 50*time.Millisecond)
	k.kube.Close()
	res := do(t, c, http.MethodGet, kubeHost+kubePods, h)
	assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
	assert.Contains(t, res.Body, "werbot: kubernetes API unavailable")
	sid := k.lastSession(t, httpsfront.Name, k.prod)
	require.NoError(t, k.terminate(t, sid, "done"))
	require.NotEmpty(t, k.querylog(t, k.web, sid, token, k.secret)) // it looks for both
	require.NotEmpty(t, logs.String(), "positive control: the gateway logs")
	for name, secret := range map[string]string{"the app token": token, "the token of the kubeconfig": k.secret} {
		assert.False(t, strings.Contains(logs.String()+res.Body, secret), name)
		assert.Zero(t, k.count(t, `SELECT (SELECT count(*) FROM audit_event WHERE strpos(data::text, $1) > 0)
			+ (SELECT count(*) FROM session s WHERE strpos(s::text, $1) > 0) + (SELECT count(*) FROM resource r WHERE strpos(r::text, $1) > 0)`, secret), name)
	}
}

// certSigner is a new key with the certificate of the CLI or run token.
func (r *agentRig) certSigner(t *testing.T, token string) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	res, err := werbotv1connect.NewCertServiceClient(http.DefaultClient, r.base).IssueUserCert(context.Background(),
		withBearer(&werbotv1.IssueUserCertRequest{PublicKey: string(gossh.MarshalAuthorizedKey(key.PublicKey()))}, token))
	require.NoError(t, err)
	cert, _, _, _, err := gossh.ParseAuthorizedKey([]byte(res.Msg.GetCertificate()))
	require.NoError(t, err)
	signer, err := gossh.NewCertSigner(cert.(*gossh.Certificate), key)
	require.NoError(t, err)
	return signer
}

// runLoggedFront runs a further instance of "gw" with an https front whose log,
// at debug level, goes to logs.
func (k *kubeStack) runLoggedFront(t *testing.T, logs *syncBuffer) {
	t.Helper()
	https := freeAddr(t)
	cfg, err := gateway.LoadConfig(nil, env(map[string]string{
		"WERBOT_GATEWAY_SERVER_URL": k.url, "WERBOT_GATEWAY_JOIN_TOKEN": k.newJoinToken(t), "WERBOT_GATEWAY_DATA_DIR": t.TempDir(),
		"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0", "WERBOT_GATEWAY_HTTPS_ADDR": https,
		"WERBOT_GATEWAY_NAME": "logged", "WERBOT_GATEWAY_DRAIN_TIMEOUT": "1s",
	}))
	require.NoError(t, err)
	require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		cfg.Metrics = reg
		return gateway.Run(ctx, cfg, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	}))
	k.fronts = append(k.fronts, https)
}

// The embedded gateway refuses a cluster on the host of the server before a
// session starts.
func TestEmbeddedGatewayRefusesLocalCluster(t *testing.T) {
	pool, url := dbtest.New(t)
	s := embeddedStack(t, pool, url, false)
	api := kubetest.New(t, kubetest.Options{})
	local := localPool(t, s.api.gws, 1, 15*time.Second)
	prod := s.createResource(t, uuid.MustParse(local.GetId()), "prod", "kubernetes",
		&kubernetesv1.Config{Mode: "kubeconfig", Server: api.URL.String(), CaPem: api.CA.PEM}, "", true)
	s.resourceReady(t, "prod")
	c, _, err := s.dial(s.gwSSH, "alice+prod", s.key)
	require.NoError(t, err)
	defer c.Close()      //nolint:errcheck // test client
	tellLocalToken(t, c) // past the refusal of a port without a token, to the address
	_, err = c.Dial("tcp", "prod:"+api.URL.Port())
	require.Error(t, err)
	assert.Zero(t, sessionCount(t, s, prod), "refused before StartSession")
	assert.Zero(t, api.Conns())
	require.Eventually(t, func() bool { // with the next heartbeat (every 15s)
		return s.count(t, `SELECT count(*) FROM audit_event WHERE action = 'session.deny'
			AND target_id = $1 AND data->>'kind' = 'stream' AND data->>'reason' = 'target_not_allowed'`, prod.String()) == 1
	}, 25*time.Second, 200*time.Millisecond)
}
