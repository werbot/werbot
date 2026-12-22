package kubeproxy_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const unavailable = "werbot: kubernetes API unavailable"

func TestNewClusterKubeconfig(t *testing.T) {
	t.Run("token", func(t *testing.T) {
		e := newEnv(t, kubetest.Options{})
		res := e.do(t, http.MethodGet, podsPath, "")
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Len(t, res.Body, kubetest.ListSize)
		require.Equal(t, "HTTP/2.0", e.only(t).Proto)
	})
	t.Run("client certificate", func(t *testing.T) {
		e := newEnv(t, kubetest.Options{})
		e.session.Secret = certConfig(e.api.CA.Issue(t, "gateway"))
		res := e.do(t, http.MethodGet, podsPath, "")
		require.Equal(t, http.StatusOK, res.StatusCode)
		seen := e.only(t)
		require.Equal(t, "gateway", seen.Client)
		require.Empty(t, seen.Header["Authorization"])
	})
	t.Run("server with a path", func(t *testing.T) {
		e := newEnv(t, kubetest.Options{})
		e.cfg.Server += "/k8s/clusters/c1"
		e.do(t, http.MethodGet, podsPath+"?limit=5", "")
		seen := e.only(t)
		require.Equal(t, "/k8s/clusters/c1"+podsPath, seen.Path)
		require.Equal(t, "limit=5", seen.Query)
	})
}

func TestNewClusterRefuses(t *testing.T) {
	d, token := &dials{}, newToken()
	good := func() (*kubernetesv1.Config, kubeproxy.Access) {
		return &kubernetesv1.Config{Mode: "kubeconfig", Server: "https://k8s.example.test"},
			kubeproxy.Access{Secret: tokenConfig(token), Dial: d.dial, PodIdentity: true}
	}
	for name, change := range map[string]func(*kubernetesv1.Config, *kubeproxy.Access){
		"":                     func(*kubernetesv1.Config, *kubeproxy.Access) {},
		"no TLS":               func(c *kubernetesv1.Config, _ *kubeproxy.Access) { c.Server = "http://k8s.example.test" },
		"no server":            func(c *kubernetesv1.Config, _ *kubeproxy.Access) { c.Server = "" },
		"a CA that is none":    func(c *kubernetesv1.Config, _ *kubeproxy.Access) { c.CaPem = "none" },
		"a cloud mode":         func(c *kubernetesv1.Config, _ *kubeproxy.Access) { c.Mode = "eks" },
		"no dialer":            func(_ *kubernetesv1.Config, a *kubeproxy.Access) { a.Dial = nil },
		"an unreadable secret": func(_ *kubernetesv1.Config, a *kubeproxy.Access) { a.Secret.Value = []byte("{" + token) },
	} {
		cfg, access := good()
		change(cfg, &access)
		c, err := kubeproxy.NewCluster(cfg, access)
		if name == "" {
			require.NoError(t, err)
			continue
		}
		require.Error(t, err, name)
		require.Nil(t, c, name)
		requireNone(t, err.Error(), "the error", token)
	}
	require.Zero(t, d.n)
}

// pod makes the test run as in a pod whose service account has token and the
// CA of api; it returns the token file.
func pod(t *testing.T, api *kubetest.Server, token string) string {
	t.Helper()
	dir := t.TempDir()
	kubeproxy.SetAccountDir(t, dir)
	t.Setenv("KUBERNETES_SERVICE_HOST", api.URL.Hostname())
	t.Setenv("KUBERNETES_SERVICE_PORT", api.URL.Port())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), []byte(api.CA.PEM), 0o600))
	file := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(file, []byte(token+"\n"), 0o600))
	return file
}

// inCluster is a session of the default mode in a pod with token.
func inCluster(t *testing.T) (e *env, tokenFile, token string) {
	t.Helper()
	e, token = newEnv(t, kubetest.Options{}), newToken()
	e.api.SetToken(token)
	e.cfg.Mode, e.cfg.Server, e.cfg.CaPem, e.session.Secret = "", "", "", gateway.Secret{}
	return e, pod(t, e.api, token), token
}

func TestNewClusterInCluster(t *testing.T) {
	e, _, _ := inCluster(t)
	res := e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "werbot:alice", e.only(t).User)

	in := kubeproxy.Access{Dial: e.session.Dial, PodIdentity: true}
	t.Run("without a CA", func(t *testing.T) {
		for _, ca := range []string{"", "none"} {
			dir := t.TempDir()
			kubeproxy.SetAccountDir(t, dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.crt"), []byte(ca), 0o600))
			_, err := kubeproxy.NewCluster(e.cfg, in)
			require.Error(t, err)
		}
	})
	t.Run("outside a cluster", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_, err := kubeproxy.NewCluster(e.cfg, in)
		require.ErrorIs(t, err, kubeproxy.ErrNotInCluster)
	})
}

// The kubelet replaces the token file while a session runs.
func TestInClusterTokenRotation(t *testing.T) {
	e, file, old := inCluster(t)
	res := e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, http.StatusOK, res.StatusCode)

	fresh := newToken()
	e.api.SetToken(fresh)
	require.NoError(t, os.WriteFile(file, []byte(fresh), 0o600))
	res = e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, http.StatusOK, res.StatusCode)

	for name, content := range map[string]string{"empty": "\n", "broken": old + "\n" + fresh} {
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		res := e.do(t, http.MethodGet, podsPath, "")
		requireStatus(t, res, 503, "ServiceUnavailable", unavailable+": the gateway cannot read its service account token")
		requireNone(t, res.Body, "the answer to "+name, old, fresh)
	}
	require.Len(t, e.api.Requests(), 2)
	e.journal(t)
	for _, l := range e.sink.lines {
		requireNone(t, l, "the querylog", old, fresh)
	}
}

func TestInClusterRefusedOnEmbedded(t *testing.T) {
	e, _, _ := inCluster(t)
	in := kubeproxy.Access{Dial: e.session.Dial, PodIdentity: true}
	_, err := kubeproxy.NewCluster(e.cfg, in)
	require.NoError(t, err)

	in.PodIdentity = false
	kubeproxy.SetAccountDir(t, filepath.Join(t.TempDir(), "none")) // a read would be the error
	for _, mode := range []string{"", "in_cluster"} {
		e.cfg.Mode = mode
		_, err = kubeproxy.NewCluster(e.cfg, in)
		require.EqualError(t, err, "gateway cannot use its own cluster identity (docs/kubernetes.md#modes)")
	}
	require.Zero(t, e.api.Conns())
}

func TestUpstreamCertificateChecked(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	res := e.do(t, http.MethodGet, podsPath, "")
	require.Equal(t, http.StatusOK, res.StatusCode)

	for name, ca := range map[string]string{"another CA": kubetest.NewCA(t).PEM, "the system roots": ""} {
		e := newEnv(t, kubetest.Options{})
		e.cfg.CaPem = ca
		res := e.do(t, http.MethodGet, podsPath, "")
		requireStatus(t, res, 503, "ServiceUnavailable", unavailable+": its certificate is not trusted")
		require.Empty(t, e.api.Requests(), name)
	}
}

// requireProxied checks that the process has a proxy for target.
func requireProxied(t *testing.T, target string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil) //nolint:noctx // not sent
	require.NoError(t, err)
	proxy, err := http.ProxyFromEnvironment(req)
	require.NoError(t, err)
	require.NotNil(t, proxy, "the process has no proxy for the server's name")
}

func TestEveryDialThroughSession(t *testing.T) {
	requireProxied(t, "https://"+kubetest.Host)
	for _, http1 := range []bool{false, true} {
		e := newEnv(t, kubetest.Options{HTTP1: http1})
		// Not a loopback address: net/http takes no proxy for one.
		e.dials.to, e.cfg.Server = e.api.URL.Host, "https://"+kubetest.Host
		for range 3 {
			res := e.do(t, http.MethodGet, podsPath, "")
			require.Equal(t, http.StatusOK, res.StatusCode)
		}
		require.Positive(t, e.dials.n)
		require.Equal(t, e.dials.n, e.api.Conns())
		for _, addr := range e.dials.addrs {
			require.Equal(t, kubetest.Host+":443", addr)
		}
	}
}

// An unknown mode is no mode, also where the default one works.
func TestUnknownModeRefused(t *testing.T) {
	e, _, _ := inCluster(t)
	for _, mode := range []string{"eks", "gke", "aks", "other"} {
		e.cfg.Mode = mode
		_, err := kubeproxy.NewCluster(e.cfg, kubeproxy.Access{Secret: tokenConfig(newToken()), Dial: e.session.Dial, PodIdentity: true})
		require.EqualError(t, err, "kubernetes: the mode is not available")
	}
}

// Only the gateway's credential can be unauthorized at the API server: kubectl
// would take that answer for one about its own token. An application or a node
// behind the server speaks for itself.
func TestUnauthorizedGateway(t *testing.T) {
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{
		"/api/v1/namespaces/{ns}/services/{name}/proxy/x": refuse, "/api/v1/nodes/{name}/proxy/metrics": refuse,
		"GET /api/v1/namespaces/{ns}/pods/{pod}/log": refuse,
	}})
	require.Equal(t, http.StatusOK, e.do(t, http.MethodGet, podsPath, "").StatusCode)
	for _, path := range []string{"/api/v1/namespaces/default/services/web/proxy/x", "/api/v1/nodes/n1/proxy/metrics", podsPath + "/web/log"} {
		require.Equal(t, http.StatusUnauthorized, e.do(t, http.MethodGet, path, "").StatusCode, path)
	}
	e.api.SetToken(newToken())
	for _, path := range []string{podsPath, "/api/v1/namespaces/proxy/pods", "/version"} {
		requireStatus(t, e.do(t, http.MethodGet, path, ""), 503, "ServiceUnavailable", unavailable+": the cluster refused the gateway's credential")
	}
}

// An answer comes in the encoding its client asked for.
func TestEncodingOfClient(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	e.raw(t, "GET "+podsPath, "Connection: close")
	require.Empty(t, e.only(t).Header["Accept-Encoding"])
	e.raw(t, "GET "+podsPath, "Connection: close", "Accept-Encoding: zstd")
	require.Equal(t, []string{"zstd"}, e.api.Requests()[1].Header["Accept-Encoding"])
}
