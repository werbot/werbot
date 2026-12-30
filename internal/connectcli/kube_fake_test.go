package connectcli

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

var clusterInfo = &sshdgram.ResourceInfo{Type: "kubernetes", Kinds: []string{"stream", "http"}, Ports: []sshdgram.Port{{Port: 443}}}

// clusterGateway is the gateway as werbot connect sees it for a cluster: each
// direct-tcpip channel reaches the HTTP server api. It records what it was told.
type clusterGateway struct {
	*fakeGateway
	api    *httptest.Server
	log    sync.Mutex
	events []string // "resource <payload>" and "open", in order
	seen   []*http.Request
	live   atomic.Int64 // channels not ended
	// hold, when set before the run, delays the answer to the sign until closed.
	hold chan struct{}
}

func (g *clusterGateway) note(event string) {
	g.log.Lock()
	defer g.log.Unlock()
	g.events = append(g.events, event)
}

func (g *clusterGateway) told() []string {
	g.log.Lock()
	defer g.log.Unlock()
	return slices.Clone(g.events)
}

func (g *clusterGateway) requests() []*http.Request {
	g.log.Lock()
	defer g.log.Unlock()
	return slices.Clone(g.seen)
}

// relay joins a direct-tcpip channel and a connection to api, half-closes included.
func (g *clusterGateway) relay(_ *ssh.Server, _ *gossh.ServerConn, nc gossh.NewChannel, _ ssh.Context) {
	g.note("open")
	ch := g.accept(nc)
	if ch == nil {
		return
	}
	g.streams.Add(1)
	g.live.Add(1)
	defer g.live.Add(-1)
	defer ch.Close() //nolint:errcheck // test server
	up, err := net.Dial("tcp", g.api.Listener.Addr().String())
	if err != nil {
		return
	}
	defer up.Close() //nolint:errcheck // test server
	go func() {
		_, _ = io.Copy(up, ch)
		_ = up.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(ch, up)
	_ = ch.CloseWrite()
}

// startCluster is a clusterGateway whose API server answers with h (nil: 200
// with "pods"), and a Config for the cluster "prod" on a free port.
func startCluster(t *testing.T, info *sshdgram.ResourceInfo, h http.HandlerFunc) (*clusterGateway, Config) {
	t.Helper()
	dir := t.TempDir()
	key := writeKey(t, filepath.Join(dir, "id"), "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := &clusterGateway{fakeGateway: &fakeGateway{addr: ln.Addr().String(), hostKey: newKey(t), info: info}}
	g.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.log.Lock()
		g.seen = append(g.seen, r.Clone(r.Context()))
		g.log.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		_, _ = io.WriteString(w, "pods")
	}))
	srv := &ssh.Server{
		PublicKeyHandler: func(_ ssh.Context, k ssh.PublicKey) bool { return !g.noKey.Load() && ssh.KeysEqual(k, key.PublicKey()) },
		ChannelHandlers:  map[string]ssh.ChannelHandler{"direct-tcpip": g.relay},
		RequestHandlers: map[string]ssh.RequestHandler{
			sshdgram.ResourceRequest: func(ctx ssh.Context, s *ssh.Server, r *gossh.Request) (bool, []byte) {
				g.note(strings.TrimSpace("resource " + string(r.Payload)))
				if len(r.Payload) > 0 && g.hold != nil {
					<-g.hold
				}
				return g.resource(ctx, s, r)
			},
			"keepalive@openssh.com": g.keepalive,
		},
	}
	srv.AddHostKey(g.hostKey)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			g.mu.Lock()
			g.conns = append(g.conns, c)
			g.mu.Unlock()
			wg.Go(func() { srv.HandleConn(c) })
		}
	})
	t.Cleanup(func() { _ = ln.Close(); g.drop(); g.api.CloseClientConnections(); wg.Wait(); g.api.Close() })
	sp := Spec{Resource: "prod", LocalPort: freePortNum(t)}
	return g, Config{Gateway: g.addr, Login: "alice", Identity: filepath.Join(dir, "id"),
		KnownHosts: filepath.Join(dir, "ssh", "known_hosts"), Specs: []Spec{sp}}
}

// cluster is a running werbot connect of a cluster and what its kubeconfig says.
type cluster struct {
	*running
	addr, path string
	rest       *rest.Config
}

var kubectlLine = regexp.MustCompile(`kubectl --kubeconfig "([^"]+)"`)

// useTempDir makes a new directory the one for temporary files: TMPDIR, on
// Windows TMP.
func useTempDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
}

// startConnected runs cfg and reads the printed kubeconfig as kubectl does,
// from its path only.
func startConnected(t *testing.T, cfg Config) *cluster {
	t.Helper()
	useTempDir(t)
	c := &cluster{running: startRun(t, cfg), addr: "127.0.0.1:" + strconv.Itoa(int(cfg.Specs[0].LocalPort))}
	require.Eventually(t, func() bool { return kubectlLine.MatchString(c.stdout.String()) },
		5*time.Second, 5*time.Millisecond, "stdout %q, stderr %q", c.stdout.String(), c.stderr.String())
	c.path = kubectlLine.FindStringSubmatch(c.stdout.String())[1]
	c.rest = loadKubeconfig(t, c.path)
	return c
}

func loadKubeconfig(t *testing.T, path string) *rest.Config {
	t.Helper()
	file, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	rc, err := clientcmd.NewDefaultClientConfig(*file, &clientcmd.ConfigOverrides{}).ClientConfig()
	require.NoError(t, err)
	return rc
}

// get lists path of the cluster as rc says.
func get(t *testing.T, rc *rest.Config, path string) (int, string) {
	t.Helper()
	hc, err := rest.HTTPClientFor(rc)
	require.NoError(t, err)
	hc.Timeout = 10 * time.Second
	defer hc.CloseIdleConnections()
	res, err := hc.Get(rc.Host + path) //nolint:gosec // the loopback port under test
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(b)
}

// noKubeconfigLeft asserts that nothing is left where the kubeconfig was made.
func noKubeconfigLeft(t *testing.T) {
	t.Helper()
	left, err := os.ReadDir(os.Getenv("TMPDIR"))
	require.NoError(t, err)
	assert.Empty(t, left, "the temporary kubeconfig is gone")
}

func decodeStatus(t *testing.T, body io.Reader) (s struct {
	Kind, APIVersion, Status, Message, Reason string
	Code                                      int
}) {
	t.Helper()
	require.NoError(t, json.NewDecoder(body).Decode(&s))
	return s
}
