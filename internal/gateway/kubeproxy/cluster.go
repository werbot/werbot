// Package kubeproxy serves the sessions of a Kubernetes cluster: it passes the
// requests of a person to the API server under the credential of the gateway,
// which acts as that person there (Kubernetes user impersonation), and writes
// each to the querylog.
package kubeproxy

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// Access is what a caller has to reach a cluster with.
type Access struct {
	Secret gateway.Secret // of mode kubeconfig
	// Dial makes every connection to the API server: Session.Dial, or the
	// guarded dialer of a check.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// PodIdentity: the gateway may use the service account of its own pod. False
	// on the server's embedded gateway, whose pod is the server's: there an
	// organization administrator would act with the server's rights.
	PodIdentity bool
}

// Cluster is the API server of a resource and the gateway's way to it.
type Cluster struct {
	host  *url.URL // https, as the config or the pod names it
	tr    *http.Transport
	token func() (string, error) // nil: the client certificate of tr signs in
}

// upstream is where a cluster is and how the gateway signs in there.
type upstream struct {
	host  *url.URL
	tls   *tls.Config
	token func() (string, error)
}

// NewCluster is the cluster of cfg, not connected yet. The error never contains
// the credential.
func NewCluster(cfg *kubernetesv1.Config, a Access) (*Cluster, error) {
	if a.Dial == nil {
		return nil, errors.New("kubernetes: no dialer")
	}
	up, err := upstreamOf(cfg, a)
	if err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	return &Cluster{host: up.host, token: up.token, tr: &http.Transport{
		// No Proxy: the variables of the gateway's process do not lead past Dial.
		DialContext: a.Dial, TLSClientConfig: up.tls, TLSHandshakeTimeout: 10 * time.Second,
		Protocols: protocols, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second,
		DisableCompression: true, // an answer passes in the encoding its client asked for
		// A watch is quiet for minutes: a connection that broke meanwhile is found by a ping.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
	}}, nil
}

func upstreamOf(cfg *kubernetesv1.Config, a Access) (upstream, error) {
	switch cmp.Or(cfg.GetMode(), kubernetes.ModeInCluster) {
	case kubernetes.ModeInCluster:
		if !a.PodIdentity {
			return upstream{}, errPodIdentity
		}
		return podUpstream()
	case kubernetes.ModeKubeconfig:
		return kubeconfigUpstream(cfg, a.Secret)
	}
	return upstream{}, errors.New("kubernetes: the mode is not available")
}

// kubeconfigUpstream is the server of cfg with the user of the kubeconfig s.
func kubeconfigUpstream(cfg *kubernetesv1.Config, s gateway.Secret) (upstream, error) {
	up, err := serverUpstream(cfg)
	if err != nil {
		return upstream{}, err
	}
	auth, err := kubernetes.ParseKubeconfig(s.Value)
	if err != nil {
		return upstream{}, err
	}
	if auth.Token != "" {
		up.token = func() (string, error) { return auth.Token, nil }
		return up, nil
	}
	pair, err := tls.X509KeyPair(auth.CertPEM, auth.KeyPEM)
	if err != nil {
		return upstream{}, errors.New("kubernetes: the client certificate of the kubeconfig is not valid")
	}
	up.tls.Certificates = []tls.Certificate{pair}
	return up, nil
}

// serverUpstream is the server of cfg without a way to sign in there.
func serverUpstream(cfg *kubernetesv1.Config) (upstream, error) {
	u, err := url.Parse(cfg.GetServer())
	if err != nil || u.Scheme != "https" || u.Host == "" { // checked again: over http the token would be in the clear
		return upstream{}, errors.New("kubernetes: server must be an https URL")
	}
	tc, err := httpproxy.UpstreamTLS(u, cfg.GetCaPem(), false, gateway.Secret{})
	return upstream{host: u, tls: tc}, err
}

// errCredential is a 401 of the cluster: of the API server, or of an aggregated one
// behind it. It is about a credential on the gateway's side, never the client's: a
// user the gateway acts as gets a 403 for what is not allowed.
var errCredential = errors.New("the cluster refused the gateway's credential")

// relayedKey marks the context of a request whose 401 may be another server's
// than the API server (target.relayed).
type relayedKey struct{}

// RoundTrip sends r to the API server signed in as the gateway; a refused
// credential is errCredential, for the client would take the answer for one about
// its own. r is not changed.
func (c *Cluster) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.send(r)
	if err != nil || res.StatusCode != http.StatusUnauthorized || r.Context().Value(relayedKey{}) != nil {
		return res, err
	}
	_ = res.Body.Close()
	return nil, errCredential
}

func (c *Cluster) send(r *http.Request) (*http.Response, error) {
	if c.token == nil {
		return c.tr.RoundTrip(r)
	}
	token, err := c.token()
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return c.tr.RoundTrip(r)
}

// Close closes the idle connections.
func (c *Cluster) Close() { c.tr.CloseIdleConnections() }
