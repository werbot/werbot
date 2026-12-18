//go:build load

package load

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/anypb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// The stand side of TestApps: the upstream, the apps domain, the site
// resource and the logins.

// appUpstream is the web application of the test: it listens on the Docker
// bridge address, where host.docker.internal of the gateways points.
type appUpstream struct {
	addr, port string
	client     *http.Client
}

func startApp(t *testing.T) appUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(bridgeIP(t), "0"))
	require.NoError(t, err)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return appUpstream{addr: ln.Addr().String(), port: port, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: *appSessions}}}
}

// setAppsDomain sets appsDomain on pool-a with a self-signed wildcard
// certificate and returns a pool that trusts it.
func setAppsDomain(t *testing.T) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "*." + appsDomain}, DNSNames: []string{"*." + appsDomain},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	_, err = st.Edge.Gateways.SetAppsDomain(t.Context(), connect.NewRequest(&werbotv1.SetAppsDomainRequest{
		GatewayId: st.PoolID.String(), Domain: appsDomain, CertPem: string(certPEM),
		KeyPem: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
	}))
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(certPEM))
	return pool
}

// addApp creates the site resource of upstream on pool-a and binds alice.
func addApp(t *testing.T, upstream string) uuid.UUID {
	t.Helper()
	cfg, err := anypb.New(&sitev1.Config{Upstream: upstream})
	require.NoError(t, err)
	res, err := st.Edge.Resources.CreateResource(t.Context(), connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: appsName, Type: "site", GatewayId: st.PoolID.String(), Config: cfg,
	}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	_, err = st.Edge.Access.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: st.AliceID.String(), ResourceId: id,
	}))
	require.NoError(t, err)
	return uuid.MustParse(id)
}

// frontClient reaches the https front of gw1 for every host, trusts ca,
// follows no redirect and keeps up to n idle connections.
func frontClient(t *testing.T, ca *x509.CertPool, n int) *http.Client {
	t.Helper()
	addr := st.Addr(t, "gw1", appsPort)
	d := net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return d.DialContext(ctx, network, addr)
			},
			MaxIdleConnsPerHost: n,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func appURL(path string) string { return "https://" + appsName + "." + appsDomain + path }

// loginAll logs alice in n times, each as a new browser, and returns the
// Cookie header values of the n app sessions.
func loginAll(t *testing.T, c *http.Client, id uuid.UUID, n int) []string {
	t.Helper()
	cookies := make([]string, n)
	var g errgroup.Group
	g.SetLimit(appsLoginers)
	for i := range n {
		g.Go(func() (err error) {
			cookies[i], err = login(t.Context(), c, id)
			return err
		})
	}
	require.NoError(t, g.Wait())
	return cookies
}

// login runs the whole login of the app: the login page binds a state to
// the browser, OpenApp gives the code URL for it, the callback redeems it.
func login(ctx context.Context, c *http.Client, id uuid.UUID) (string, error) {
	res, err := c.Get(appURL("/.werbot/login?next=/")) //nolint:noctx // bounded by the client timeout
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	state := cookieOf(res, httpsfront.StateCookie)
	if res.StatusCode != http.StatusFound || state == "" {
		return "", fmt.Errorf("login page: status %d", res.StatusCode)
	}
	open, err := werbotv1connect.NewAppServiceClient(st.Edge.HTTP, st.Edge.BaseURL).OpenApp(ctx,
		connect.NewRequest(&werbotv1.OpenAppRequest{ResourceId: id.String(), Next: "/", State: state}))
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, open.Msg.GetUrl(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Cookie", httpsfront.StateCookie+"="+state)
	res, err = c.Do(req)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	token := cookieOf(res, httpsfront.CookieName)
	if res.StatusCode != http.StatusSeeOther || token == "" {
		return "", fmt.Errorf("callback: status %d", res.StatusCode)
	}
	return httpsfront.CookieName + "=" + token, nil
}

// cookieOf is the value of the cookie name that res sets, "" without one.
func cookieOf(res *http.Response, name string) string {
	for _, c := range res.Cookies() {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}
