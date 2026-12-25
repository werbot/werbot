//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
	"github.com/werbot/werbot/internal/platform/dockertest"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Clusters of the red-team stand (stage К4): kubernetes resources of pool-a
// whose API server is a double in the test process (kubetest), which keeps
// every request it got. The gateways reach it as host.docker.internal. The
// scenarios of a real cluster are in kube_kind_test.go.
const (
	kubeA, kubeB = "rt-kube-a", "rt-kube-b"
	kubeGroup    = "rt-devs" // the group everyone has in the doubles
	kubePods     = "/api/v1/namespaces/default/pods"
	kubeWeb      = kubePods + "/web" // the pod of the doubles
	kubeGreeting = "hello from the pod"
	kubeExit     = 3 // the exit code of greet
	// kubeRevoked bounds the time a revoked token still opens a cluster (К4 §7).
	kubeRevoked = 30 * time.Second
	// kubeWait bounds the wait for what a cluster gets or answers and for the end
	// of a command: a loaded server is slow, a failure takes this long.
	kubeWait = 30 * time.Second
)

// kube is a kubernetes resource and the double behind it.
type kube struct {
	api    *kubetest.Server
	id     uuid.UUID
	name   string
	secret string // the token of the gateway: never print it
	pods   string // the pods its group may list
	node   string // of kind: the container of the API server

	unsigned atomic.Int64 // requests without the token of the gateway: the double keeps none of them

	mu  sync.Mutex
	ran []uuid.UUID // the session each command of the pods ran in
}

// newKube is the kubernetes resource name, bound to alice, whose double answers
// routes besides the exec and attach of its pods; Cleanup deletes it. It returns
// once gw1 and gw2 both serve it to alice.
func newKube(t *testing.T, name string, routes map[string]http.HandlerFunc) *kube {
	t.Helper()
	apps(t) // the apps domain gives the cluster its address
	k := &kube{name: name, secret: rand.Text(), pods: kubePods}
	all := map[string]http.HandlerFunc{kubetest.ExecPath: k.pod}
	maps.Copy(all, routes)
	k.api = kubetest.New(t, kubetest.Options{Token: k.secret, Routes: all})
	server, ca := serveOnHost(t, http.HandlerFunc(k.serve))
	t.Cleanup(func() { assert.Zero(t, k.unsigned.Load(), "%s got requests that did not sign in as the gateway", name) })
	k.id = addBound(t, st.Edge, &werbotv1.CreateResourceRequest{Name: name, Type: kubernetes.TypeName, GatewayId: st.PoolID.String()},
		kubeConfig(server, ca, kubeGroup))
	setKubeconfig(t, k.id, []byte(`{"current-context":"c","contexts":[{"name":"c","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"`+k.secret+`"}}]}`))
	for _, gw := range []string{"gw1", "gw2"} {
		k.waitServed(t, newBrowser(t, gw))
	}
	return k
}

// kubeConfig is a config that gives everyone groups.
func kubeConfig(server, ca string, groups ...string) *kubernetesv1.Config {
	return &kubernetesv1.Config{Mode: kubernetes.ModeKubeconfig, Server: server, CaPem: ca,
		GroupMap: []*kubernetesv1.GroupMapping{{TeamId: kubernetes.AllTeams, Groups: groups}}}
}

func setKubeconfig(t *testing.T, id uuid.UUID, file []byte) {
	t.Helper()
	_, err := st.Edge.Resources.SetCredential(t.Context(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: id.String(), Kind: "kubeconfig", Value: file,
	}))
	require.NoError(t, err)
}

// serveOnHost serves h over TLS and HTTP/1.1 where only this host and its
// containers reach it, until Cleanup; it returns its URL and the CA of its
// certificate.
func serveOnHost(t *testing.T, h http.Handler) (base, ca string) {
	t.Helper()
	conf, err := p3stand.ServerTLS(cluster.CertDir, p3stand.FakeHost)
	require.NoError(t, err)
	ca, err = p3stand.CAPEM(cluster.CertDir)
	require.NoError(t, err)
	host, err := dockertest.HostGateway(t.Context())
	require.NoError(t, err)
	ln, err := tls.Listen("tcp", net.JoinHostPort(host, "0"), conf)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: reqTimeout}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + net.JoinHostPort(p3stand.FakeHost, port), ca
}

// serve is the double with a count of the requests that do not sign in; the health
// check asks for the version without a credential.
func (k *kube) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/version" && !slices.Equal(r.Header["Authorization"], []string{"Bearer " + k.secret}) {
		k.unsigned.Add(1)
	}
	k.api.ServeHTTP(w, r)
}

// pod answers an exec or attach as a kubelet: greet ends with kubeExit, anything
// else runs until its client leaves.
func (k *kube) pod(w http.ResponseWriter, r *http.Request) {
	kubetest.Exec(func(ctx context.Context, c *kubetest.Command) error {
		k.mu.Lock()
		k.ran = append(k.ran, sessionOf(r.Header))
		k.mu.Unlock()
		if _, err := c.Stdout.Write([]byte(kubeGreeting + "\n")); err != nil {
			return err
		}
		if slices.Equal(c.Args, []string{"greet"}) {
			return &kubeproxy.ExitError{Code: kubeExit}
		}
		<-ctx.Done()
		return ctx.Err()
	})(w, r)
}

// sessionOf is the session a request names to the cluster, uuid.Nil for none or
// for more than one.
func sessionOf(h http.Header) uuid.UUID {
	var ids []string
	for name, values := range h {
		if strings.EqualFold(name, "Impersonate-Extra-werbot.io%2Fsession") {
			ids = append(ids, values...)
		}
	}
	id, err := uuid.Parse(strings.Join(ids, ","))
	if err != nil {
		return uuid.Nil
	}
	return id
}

// commands are the sessions of the commands the pods ran so far.
func (k *kube) commands() []uuid.UUID {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.ran)
}

// seen are the requests the cluster got but for those the gateway makes for
// itself: the checks of the resource.
func (k *kube) seen() []kubetest.Seen {
	return slices.DeleteFunc(k.api.Requests(), func(s kubetest.Seen) bool {
		return s.Path == "/version" || strings.HasSuffix(s.Path, "/selfsubjectaccessreviews")
	})
}

func (k *kube) url(path string) string { return appURL(k.name, path) }

// cliApps is AppService as the CLI profile in dir calls it: what kubectl's
// exec plugin does.
func cliApps(t *testing.T, dir string) werbotv1connect.AppServiceClient {
	t.Helper()
	return werbotv1connect.NewAppServiceClient(cluster.ProfileHTTP(t, dir), st.Edge.BaseURL)
}

// openKube is a new token of c's user for the cluster id: never print it.
func openKube(t *testing.T, c werbotv1connect.AppServiceClient, id uuid.UUID) string {
	t.Helper()
	res, err := c.OpenAppToken(t.Context(), connect.NewRequest(&werbotv1.OpenAppTokenRequest{ResourceId: id.String()}))
	require.NoError(t, err)
	return res.Msg.GetToken()
}

// bearer is h (nil: a new header) with token as kubectl sends it.
func bearer(h http.Header, token string) http.Header {
	if h = h.Clone(); h == nil {
		h = http.Header{}
	}
	h["Authorization"] = []string{"Bearer " + token}
	return h
}

// list is the status of a list of the pods with token through b; 0 without an answer.
func (k *kube) list(b browser, token string) int {
	r, err := b.send(http.MethodGet, k.url(k.pods), bearer(nil, token))
	if err != nil {
		return 0
	}
	return r.code
}

// waitServed waits until b serves the cluster to alice and returns the token it
// was served to.
func (k *kube) waitServed(t *testing.T, b browser) string {
	t.Helper()
	token := openKube(t, cliApps(t, home), k.id)
	require.True(t, within(appsReady, func() bool { return k.list(b, token) == http.StatusOK }), "%s does not reach its cluster", k.name)
	return token
}

// upgradeOf is an upgrade to protocol as kubectl asks for it.
func upgradeOf(protocol, stream string) http.Header {
	h := http.Header{"Connection": {"Upgrade"}, "Upgrade": {protocol}}
	if protocol == "websocket" {
		h["Sec-WebSocket-Version"], h["Sec-WebSocket-Key"], h["Sec-WebSocket-Protocol"] = []string{"13"}, []string{"cmVkLXRlYW0tcmVkLXRlYQ=="}, []string{stream}
	} else {
		h["X-Stream-Protocol-Version"] = []string{stream}
	}
	return h
}

func execUpgrade() http.Header    { return upgradeOf("websocket", "v5.channel.k8s.io") }
func forwardUpgrade() http.Header { return upgradeOf("SPDY/3.1", "portforward.k8s.io") }

// upgrade sends method of u with h and returns the status. The gateway itself
// answers an exec with 101, before the child and the cluster: then this reads
// until the status of the command came, which must be within kubeWait. The 101 of
// a port-forward is the cluster's: it leaves at once.
func (b browser) upgrade(t *testing.T, method, u string, h http.Header) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), kubeWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	require.NoError(t, err)
	req.Header = h
	res, err := b.c.Do(req)
	if failed, ok := errors.AsType[*url.Error](err); ok {
		err = failed.Err // without the address, which has the query
	}
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	if res.StatusCode != http.StatusSwitchingProtocols || strings.Contains(req.URL.Path, "portforward") {
		return res.StatusCode
	}
	defer context.AfterFunc(ctx, func() { _ = res.Body.Close() })()
	var got strings.Builder
	for buf := make([]byte, 4<<10); err == nil && !strings.Contains(got.String(), `"status":`); {
		var n int
		n, err = res.Body.Read(buf)
		got.Write(buf[:n])
	}
	require.True(t, strings.Contains(got.String(), `"status":`), "a command ended without its status: %v", err)
	return res.StatusCode
}
