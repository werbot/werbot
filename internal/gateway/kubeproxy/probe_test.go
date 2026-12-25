package kubeproxy_test

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// The check of a cluster asks for its version without any credential: neither
// that of the pod nor one of a client certificate. Any answer means it is there.
func TestProbe(t *testing.T) {
	var got []*http.Request
	code := http.StatusOK
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(code)
	}))
	defer api.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}))
	d := &dials{}
	probe := func(ctx context.Context, c *kubernetesv1.Config) error {
		return kubeproxy.New().Probe(ctx, resource(t, c), d.dial)
	}
	cfg := func() *kubernetesv1.Config {
		return &kubernetesv1.Config{Mode: "kubeconfig", Server: api.URL + "/k8s", CaPem: caPEM}
	}
	for _, code = range []int{http.StatusOK, http.StatusUnauthorized, http.StatusFound, http.StatusInternalServerError} {
		got = nil
		require.NoError(t, probe(t.Context(), cfg()), code)
		require.Len(t, got, 1, "one request, no redirect followed")
		require.Equal(t, "GET /k8s/version", got[0].Method+" "+got[0].URL.Path)
		require.Empty(t, got[0].Header["Authorization"])
		require.Empty(t, got[0].TLS.PeerCertificates)
		for name := range got[0].Header {
			require.False(t, strings.HasPrefix(name, "Impersonate-"), name)
		}
	}
	require.Equal(t, 4, d.n, "through the dialer of the check")

	got = nil
	untrusted := cfg()
	untrusted.CaPem = kubetest.NewCA(t).PEM
	require.Error(t, probe(t.Context(), untrusted), "a certificate of another CA")
	api.Close()
	require.Error(t, probe(t.Context(), cfg()), "nothing listens")
	bad := cfg()
	bad.Server = strings.Replace(api.URL, "https", "http", 1)
	before := d.n
	require.EqualError(t, probe(t.Context(), bad), "kubernetes: server must be an https URL")
	require.Equal(t, before, d.n)
	require.Empty(t, got)
	require.Error(t, kubeproxy.New().Probe(t.Context(), gateway.Resource{Config: []byte("{")}, d.dial))
}

// The check of mode in_cluster: refused without a pod identity of its own, and
// with one it still sends no token.
func TestProbeInCluster(t *testing.T) {
	e, _, _ := inCluster(t)
	r := resource(t, e.cfg)
	require.EqualError(t, kubeproxy.New().Probe(t.Context(), r, e.session.Dial), noPodIdentity)
	require.Zero(t, e.api.Conns())

	own := gateway.WithPodIdentity(t.Context())
	require.NoError(t, kubeproxy.New().Probe(own, r, e.session.Dial))
	require.Equal(t, 1, e.api.Conns())
	require.Empty(t, e.api.Requests(), "the request did not sign in")
	require.Eventually(t, func() bool { return e.api.Open() == 0 }, 5*time.Second, time.Millisecond, "the connection is closed")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	require.ErrorIs(t, kubeproxy.New().Probe(own, r, e.session.Dial), kubeproxy.ErrNotInCluster)
}

// The check dials the cluster itself where the process has a proxy for its name.
func TestProbeTakesNoProxy(t *testing.T) {
	requireProxied(t, "https://"+kubetest.Host)
	e := newEnv(t, kubetest.Options{})
	e.dials.to, e.cfg.Server = e.api.URL.Host, "https://"+kubetest.Host
	require.NoError(t, kubeproxy.New().Probe(t.Context(), resource(t, e.cfg), e.session.Dial))
	require.Equal(t, []string{kubetest.Host + ":443"}, e.dials.addrs)
}

// The guard reads the address from the endpoint of the type: it is the one the
// connector dials.
func TestClusterAddressGuarded(t *testing.T) {
	e := newEnv(t, kubetest.Options{})
	r := resource(t, e.cfg)
	ep, ok, err := r.Endpoint()
	require.NoError(t, err)
	require.True(t, ok)
	var dialed []string
	require.NoError(t, kubeproxy.New().Probe(t.Context(), r, func(ctx context.Context, network, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return e.session.Dial(ctx, network, address)
	}))
	require.Len(t, dialed, 1)
	u := url.URL{Host: dialed[0]}
	require.Equal(t, ep.Host, u.Hostname())
}
