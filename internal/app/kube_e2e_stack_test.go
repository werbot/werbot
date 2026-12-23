package app

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// kindStack is an execStack whose cluster "prod" is the one of kind, reached
// with the service account of the chart; alice's groups there are e2e-users.
type kindStack struct {
	*execStack
	*kindAdmin
	cli  string // the werbot binary
	home string // of alice's werbot
	ns   string // of the chart release
}

// startKind is the stand: the chart's account, the stack, the werbot binary and
// alice's login.
func startKind(t *testing.T) *kindStack {
	t.Helper()
	admin := startAdmin(t)
	ns := admin.namespace(t)
	_, err := admin.install(t, ns, kindChart, "--set", "kubernetes.inCluster=true", "--set", "kubernetes.groups={e2e-users}")
	require.NoError(t, err)
	k := &kindStack{execStack: &execStack{kubeStack: &kubeStack{tokenStack: startTokens(t)}}, kindAdmin: admin, ns: ns,
		cli: filepath.Join(t.TempDir(), "werbot")}
	out, err := exec.Command("go", "build", "-o", k.cli, "../../cmd/werbot").CombinedOutput() //nolint:gosec,noctx // the CLI of this tree
	require.NoError(t, err, "%s", out)
	k.home, k.profile = k.cliLogin(t, false)
	k.prod = k.cluster(t, "prod", admin.token(t, ns), "e2e-users")
	health := k.checked(t, k.prod)
	require.Equal(t, werbotv1.ResourceHealth_STATE_HEALTHY, health.GetState(), "%s", health.GetError())
	require.Empty(t, health.GetWarnings(), "the chart's account has what it needs and no more")
	return k
}

// cluster is a new resource of the kind cluster, signed in with token, that maps
// everyone to groups, bound to alice.
func (k *kindStack) cluster(t *testing.T, name, token string, groups ...string) uuid.UUID {
	t.Helper()
	id := k.createResource(t, k.gatewayID, name, "kubernetes", &kubernetesv1.Config{Mode: "kubeconfig", Server: k.server, CaPem: string(k.ca),
		GroupMap: []*kubernetesv1.GroupMapping{{TeamId: "*", Groups: groups}}}, "", true)
	k.credential(t, id, token)
	return id
}

func (k *kindStack) credential(t *testing.T, id uuid.UUID, token string) {
	t.Helper()
	_, err := k.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id.String(), Kind: "kubeconfig",
		Value: []byte("current-context: c\ncontexts: [{name: c, context: {user: u}}]\nusers: [{name: u, user: {token: " + token + "}}]\n")}))
	require.NoError(t, err)
}

// checkWait is the longest a resource check takes to show: a new resource or
// credential is read in the next pass of the gateway's checks (60 s, ±20 %)
// and reported with its next heartbeat (15 s), plus the check itself.
const checkWait = 2 * time.Minute

// health is the health of id as the API shows it now.
func (k *kindStack) health(t require.TestingT, id uuid.UUID) *werbotv1.ResourceHealth {
	res, err := k.api.res.GetResource(context.Background(), connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
	require.NoError(t, err)
	return res.Msg.GetResource().GetHealth()
}

// checked waits for the resource check of id.
func (k *kindStack) checked(t *testing.T, id uuid.UUID) (health *werbotv1.ResourceHealth) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		health = k.health(c, id)
		require.NotEmpty(c, health.GetVersion(), "no check yet")
	}, checkWait, 500*time.Millisecond)
	return health
}

// login is werbot kube login for cluster name: the kubeconfig it writes, made to
// reach the front of the test as if apps.test were a real name.
func (k *kindStack) login(t *testing.T, name string) kubectl {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, "kubeconfig")
	cmd := exec.Command(k.cli, "kube", "login", name, "--kubeconfig", config) //nolint:gosec,noctx // the binary built above
	cmd.Env = []string{"HOME=" + home, "WERBOT_HOME=" + k.home, "KUBECONFIG=" + config}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	c, err := tls.Dial("tcp", k.fronts[0], &tls.Config{RootCAs: k.roots, ServerName: name + "." + e2eAppsDomain, MinVersion: tls.VersionTLS12}) //nolint:noctx // loopback
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // only its certificate counts
	chain := c.ConnectionState().VerifiedChains[0]
	ca := filepath.Join(home, "front.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[len(chain)-1].Raw}), 0o600))
	proxy, err := proxyTo(t, k.fronts[0])(nil)
	require.NoError(t, err)
	kc := kubectl{kubectlBin: k.kubectls[len(k.kubectls)-1], config: config, home: home, websocket: true} // the default of exec and cp
	kc.ok(t, "config", "set", "clusters.werbot-"+name+".proxy-url", proxy.String())
	kc.ok(t, "config", "set", "clusters.werbot-"+name+".certificate-authority", ca)
	var r outcome
	require.Eventually(t, func() bool { // until the token and the binding reach the front, the answer is the gateway's
		r = kc.run(t, nil, "get", "--raw", "/api") // get pods would hide the answer behind discovery
		return r.code == 0 || strings.Contains(r.errOut, "cannot impersonate")
	}, settle, 200*time.Millisecond, "the front serves the new token: %v", &r)
	return kc
}

// parent is the newest session of the cluster id that is no child.
func (k *kindStack) parent(t *testing.T, id uuid.UUID) (sid uuid.UUID) {
	t.Helper()
	require.NoError(t, k.pool.QueryRow(context.Background(),
		"SELECT id FROM session WHERE resource_id = $1 AND parent_id IS NULL ORDER BY started_at DESC LIMIT 1", id).Scan(&sid))
	return sid
}

// terminate is TerminateSession as the web UI calls it, with alice's one
// sign-in: a sign-in for each would reach the limit of the server.
func (k *kindStack) terminate(t *testing.T, sid uuid.UUID, reason string) error {
	t.Helper()
	_, err := werbotv1connect.NewSessionServiceClient(k.web, k.url).TerminateSession(context.Background(),
		connect.NewRequest(&werbotv1.TerminateSessionRequest{Id: sid.String(), Reason: reason}))
	return err
}
