package connectcli

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// A cluster gets a TLS port and a kubeconfig of its own: kubectl reads it,
// reaches the API server with the token checked and removed at the local port,
// and the file goes with the command. The gateway is told that the port asks
// for a token before the first channel.
func TestConnectKubeconfigTLS(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	assert.Contains(t, c.stdout.String(), "prod → "+c.addr+" (kubernetes)\n")
	assert.Equal(t, "https://"+c.addr, c.rest.Host)
	assert.NotEmpty(t, c.rest.CAData)
	assert.False(t, c.rest.Insecure)
	require.Len(t, c.rest.BearerToken, 47)
	if runtime.GOOS != "windows" {
		for path, mode := range map[string]os.FileMode{c.path: 0o600, filepath.Dir(c.path): 0o700} {
			fi, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, mode, fi.Mode().Perm(), path)
		}
	}

	code, body := get(t, c.rest, "/api/v1/pods")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "pods", body)
	seen := g.requests()
	require.Len(t, seen, 1)
	assert.Empty(t, seen[0].Header.Values("Authorization"), "the token stops at the local port")
	assert.Equal(t, c.addr, seen[0].Host)
	assert.Equal(t, []string{"resource", "resource " + sshdgram.LocalTokenSign, "open"}, g.told())
	assert.NotContains(t, c.stdout.String()+c.stderr.String(), c.rest.BearerToken)

	require.NoError(t, c.stop(t))
	noKubeconfigLeft(t)
	dialRefused(t, c.addr, "the local port closes")
}

// The local port answers a request without its token, or from another host or
// page, with a Status of 403; nothing reaches the gateway.
func TestConnectKubernetesTokenRequired(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	token := c.rest.BearerToken
	tlsConf, err := tlsOf(c)
	require.NoError(t, err)
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConf}, Timeout: 5 * time.Second}
	defer hc.CloseIdleConnections()
	do := func(host string, h http.Header) *http.Response {
		req, err := http.NewRequest(http.MethodGet, c.rest.Host+"/api", nil)
		require.NoError(t, err)
		req.Header, req.Host = h, host
		res, err := hc.Do(req)
		require.NoError(t, err)
		return res
	}
	bearer := "Bearer " + token
	for name, tc := range map[string]struct {
		host   string
		h      http.Header
		reason string
	}{
		"no token":             {"", http.Header{}, "invalid session token"},
		"another token":        {"", http.Header{"Authorization": {"Bearer " + NewToken()}}, "invalid session token"},
		"a cut token":          {"", http.Header{"Authorization": {bearer[:len(bearer)-1]}}, "invalid session token"},
		"a foreign host":       {"cluster.example.test", http.Header{"Authorization": {bearer}}, "foreign host"},
		"a foreign origin":     {"", http.Header{"Authorization": {bearer}, "Origin": {"https://evil.example.test"}}, "foreign origin"},
		"the http origin":      {"", http.Header{"Authorization": {bearer}, "Origin": {"http://" + c.addr}}, "foreign origin"},
		"a bearer subprotocol": {"", http.Header{"Sec-WebSocket-Protocol": {"base64url.bearer.authorization.k8s.io." + token}}, "invalid session token"},
	} {
		res := do(tc.host, tc.h)
		assert.Equal(t, http.StatusForbidden, res.StatusCode, name)
		st := decodeStatus(t, res.Body)
		_ = res.Body.Close()
		assert.Equal(t, "Status", st.Kind, name)
		assert.Equal(t, "Forbidden", st.Reason, name)
		assert.Equal(t, http.StatusForbidden, st.Code, name)
		assert.Equal(t, "werbot: invalid local session token", st.Message, name)
		require.Eventually(t, func() bool {
			return strings.Contains(c.stderr.String(), "prod: local connection refused: "+tc.reason+"\n")
		}, 5*time.Second, 5*time.Millisecond, name)
	}
	plain, err := http.Get("http://" + c.addr + "/api") //nolint:noctx // a loopback test address
	require.NoError(t, err)
	_ = plain.Body.Close()
	assert.Equal(t, http.StatusBadRequest, plain.StatusCode, "plain HTTP")
	conn, err := tls.Dial("tcp", c.addr, tlsConf) //nolint:noctx // loopback
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = io.WriteString(conn, "OPTIONS * HTTP/1.1\r\nHost: "+c.addr+"\r\n\r\n")
	require.NoError(t, err)
	res0, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	_ = res0.Body.Close()
	_ = conn.Close()
	assert.Equal(t, http.StatusForbidden, res0.StatusCode, "OPTIONS * shows the token like any request")
	assert.Zero(t, g.streams.Load(), "no refused request reaches the gateway")
	assert.Empty(t, g.requests())
	assert.NotContains(t, c.stderr.String(), token)

	res := do("", http.Header{"Authorization": {bearer}, "Origin": {"https://" + c.addr}})
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode, "the token opens the port")
}

func tlsOf(c *cluster) (*tls.Config, error) {
	return rest.TLSConfigFor(c.rest)
}

// The port listens on the loopback address only.
func TestConnectKubernetesLoopback(t *testing.T) {
	_, cfg := startCluster(t, clusterInfo, nil)
	c := startConnected(t, cfg)
	_, port, err := net.SplitHostPort(c.addr)
	require.NoError(t, err)
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	tried := 0
	for _, a := range addrs {
		ip, ok := a.(*net.IPNet)
		if !ok || ip.IP.IsLoopback() || ip.IP.To4() == nil {
			continue
		}
		tried++
		d := net.Dialer{Timeout: time.Second}
		conn, err := d.Dial("tcp", net.JoinHostPort(ip.IP.String(), port)) //nolint:noctx // test
		if err == nil {
			_ = conn.Close()
		}
		assert.Error(t, err, ip.IP.String())
	}
	if tried == 0 {
		t.Skip("no address but loopback")
	}
}

const kubeOut = "WERBOT_TEST_KUBE_OUT"

// TestKubeExecChild is the --exec command of TestConnectKubernetesExec: it
// lists through KUBECONFIG, writes its path to the file in
// WERBOT_TEST_KUBE_OUT and exits 3 when the request came back.
func TestKubeExecChild(t *testing.T) {
	out := os.Getenv(kubeOut)
	if out == "" {
		t.Skip("run by TestConnectKubernetesExec")
	}
	path := os.Getenv("KUBECONFIG")
	require.NoError(t, os.WriteFile(out, []byte(path+"\n"+os.Getenv("WERBOT_SITE_URL")+os.Getenv("WERBOT_SITE_TOKEN")), 0o600)) //nolint:gosec // the test's temp file
	if code, body := get(t, loadKubeconfig(t, path), "/api"); code == http.StatusOK && body == "pods" {
		os.Exit(3)
	}
	os.Exit(1)
}

// --exec gives a cluster's command KUBECONFIG, not the variables of a site,
// returns its exit code and removes the file.
func TestConnectKubernetesExec(t *testing.T) {
	g, cfg := startCluster(t, clusterInfo, nil)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "the-user's-own"))
	out := filepath.Join(t.TempDir(), "path")
	t.Setenv(kubeOut, out)
	cfg.Exec = os.Args[0] + " -test.run=^TestKubeExecChild$"
	r := startRun(t, cfg)
	err := r.wait(t)
	ee, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "%v; stderr %q", err, r.stderr.String())
	assert.Equal(t, 3, ee.ExitCode(), "the request came back")
	assert.Equal(t, int64(1), g.streams.Load())

	b, err := os.ReadFile(out) //nolint:gosec // test temp file
	require.NoError(t, err)
	path, site, _ := strings.Cut(string(b), "\n")
	assert.True(t, strings.HasPrefix(path, os.Getenv("TMPDIR")), "%s", path)
	assert.Empty(t, site, "no WERBOT_SITE_* for a cluster")
	assert.NotContains(t, r.stdout.String(), "kubectl", "no hint with --exec")
	noKubeconfigLeft(t)
}

// The kubeconfig is gone however werbot connect ends.
func TestConnectKubernetesKubeconfigRemoved(t *testing.T) {
	t.Run("the command does not start", func(t *testing.T) {
		_, cfg := startCluster(t, clusterInfo, nil)
		t.Setenv("TMPDIR", t.TempDir())
		cfg.Exec = filepath.Join(t.TempDir(), "missing")
		require.ErrorContains(t, startRun(t, cfg).wait(t), "missing")
		noKubeconfigLeft(t)
	})
	t.Run("a later resource fails", func(t *testing.T) {
		_, cfg := startCluster(t, clusterInfo, nil)
		cfg.Specs = append(cfg.Specs, cfg.Specs[0]) // the same local port
		t.Setenv("TMPDIR", t.TempDir())
		require.ErrorContains(t, startRun(t, cfg).wait(t), "is busy")
		noKubeconfigLeft(t)
	})
	t.Run("the gateway ends the link for good", func(t *testing.T) {
		g, cfg := startCluster(t, clusterInfo, nil)
		c := startConnected(t, cfg)
		g.noKey.Store(true)
		g.drop()
		require.Error(t, c.wait(t), "the refused key ends the client")
		noKubeconfigLeft(t)
	})
}

// A cluster's port asks for a token whatever kinds the gateway names.
func TestConnectKubernetesAlwaysAsksForAToken(t *testing.T) {
	g, cfg := startCluster(t, &sshdgram.ResourceInfo{Type: "kubernetes", Kinds: []string{"stream"}, Ports: clusterInfo.Ports}, nil)
	c := startConnected(t, cfg)
	require.Len(t, c.rest.BearerToken, 47)
	conf, err := tlsOf(c)
	require.NoError(t, err)
	tr := &http.Transport{TLSClientConfig: conf}
	defer tr.CloseIdleConnections()
	res, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(c.rest.Host + "/api") //nolint:noctx // loopback
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
	assert.Zero(t, g.streams.Load())
}
