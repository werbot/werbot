//go:build redteam

package redteam

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// Apps of the red-team stand (stage К1): site resources of pool-a on
// httpecho (test/targets/apps.yaml) under appsDomain, reached through the
// https front of gw1 and gw2 with a certificate made in the test.
const (
	appsCompose = "../targets/apps.yaml" // cluster.Up adds it after the stand's two compose files
	appsDomain  = "apps.redteam.test"
	appsPort    = 8443 // the gateways' https front in their containers
	appUpstream = "http://httpecho:8080"
	appA, appB  = "rt-app-a", "rt-app-b"
	// appsReady bounds a new resource reaching both snapshots and the
	// front's next certificate load (httpsfront.CertRetry) plus a margin.
	appsReady  = time.Minute
	reqTimeout = 10 * time.Second
)

var (
	appsOnce sync.Once
	appsCA   *x509.CertPool // trusts the apps certificate; set by the first apps call
)

// apps is begin plus the apps domain of pool-a, set by its first call, and
// the site resources names on httpecho, bound to alice and deleted in
// Cleanup. It returns their ids once gw1 and gw2 both serve each to alice.
func apps(t *testing.T, names ...string) map[string]uuid.UUID {
	t.Helper()
	begin(t)
	appsOnce.Do(func() { appsCA = setAppsDomain(t) })
	require.NotNil(t, appsCA, "apps domain setup failed in an earlier test")
	ids := map[string]uuid.UUID{}
	for _, name := range names {
		ids[name] = addApp(t, name)
	}
	for _, gw := range []string{"gw1", "gw2"} {
		b := newBrowser(t, gw)
		for name, id := range ids {
			b.waitServed(t, name, id)
		}
	}
	return ids
}

// setAppsDomain sets appsDomain on pool-a with a fresh self-signed wildcard
// certificate and returns a pool that trusts it. The domain stays for the
// stand: it changes nothing but the https front.
func setAppsDomain(t *testing.T) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		Subject:      pkix.Name{CommonName: "*." + appsDomain},
		DNSNames:     []string{"*." + appsDomain},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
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

// addApp creates the site resource name on httpecho (WebSocket allowed) on
// pool-a, binds alice to it and deletes it in Cleanup.
func addApp(t *testing.T, name string) uuid.UUID {
	t.Helper()
	cfg, err := anypb.New(&sitev1.Config{Upstream: appUpstream, AllowWebsocket: true})
	require.NoError(t, err)
	res, err := st.Edge.Resources.CreateResource(t.Context(), connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: name, Type: "site", GatewayId: st.PoolID.String(), Config: cfg,
	}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	ctx := context.WithoutCancel(t.Context())
	t.Cleanup(func() {
		_, err := st.Edge.Resources.DeleteResource(ctx, connect.NewRequest(&werbotv1.DeleteResourceRequest{Id: id}))
		assert.NoError(t, err)
	})
	_, err = st.Edge.Access.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: st.AliceID.String(), ResourceId: id,
	}))
	require.NoError(t, err)
	return uuid.MustParse(id)
}

// appURL is the https URL of path on the host of app.
func appURL(app, path string) string { return "https://" + app + "." + appsDomain + path }

// withApp is h (nil: a new header) with the app session cookie of token.
func withApp(h http.Header, token string) http.Header {
	if h == nil {
		h = http.Header{}
	}
	h.Add("Cookie", httpsfront.CookieName+"="+token)
	return h
}

// browser is a client of the apps domain through the https front of one
// gateway: it trusts the apps certificate, dials the gateway for every
// host, follows no redirect, keeps no cookie jar (the tests set Cookie
// themselves) and opens a connection per request.
type browser struct{ c *http.Client }

func newBrowser(t *testing.T, gw string) browser {
	t.Helper()
	addr := st.Addr(t, gw, appsPort) // resolved per test: a restart moves it
	d := net.Dialer{Timeout: 5 * time.Second}
	return browser{c: &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: appsCA, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return d.DialContext(ctx, network, addr)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// reply is an answer of the front: status, headers and body. A body may
// hold what a scenario looks for: never print it.
type reply struct {
	code   int
	header http.Header
	body   string
}

// send sends method of url with h (nil: none) and reads the answer.
func (b browser) send(method, url string, h http.Header) (reply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return reply{}, err
	}
	if h != nil {
		req.Header = h
	}
	return do(b.c, req)
}

// do sends req with c and reads the answer.
func do(c *http.Client, req *http.Request) (reply, error) {
	res, err := c.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return reply{code: res.StatusCode, header: res.Header, body: string(body)}, err
}

// get is send of a GET that must get an answer.
func (b browser) get(t *testing.T, url string, h http.Header) reply {
	t.Helper()
	r, err := b.send(http.MethodGet, url, h)
	require.NoError(t, err, "GET %s", url)
	return r
}

// startLogin opens the login page of app and returns the state the front
// binds to this browser.
func (b browser) startLogin(t *testing.T, app string) string {
	t.Helper()
	r := b.get(t, appURL(app, "/.werbot/login?next=/"), nil)
	require.Equal(t, http.StatusFound, r.code, "login page of %s", app)
	return setCookie(t, r, httpsfront.StateCookie)
}

// redeem sends the login code URL u with the state cookie of state (none
// when state is empty).
func (b browser) redeem(t *testing.T, u, state string) reply {
	t.Helper()
	h := http.Header{}
	if state != "" {
		h.Set("Cookie", httpsfront.StateCookie+"="+state)
	}
	return b.get(t, u, h)
}

// login runs the whole login of app in this browser and returns alice's app
// session token.
func (b browser) login(t *testing.T, app string, id uuid.UUID) string {
	t.Helper()
	state := b.startLogin(t, app)
	r := b.redeem(t, openApp(t, id, state), state)
	require.Equal(t, http.StatusSeeOther, r.code, "login of %s", app)
	return setCookie(t, r, httpsfront.CookieName)
}

// waitServed waits until the front routes app, then until an app session
// of alice gets through it to httpecho.
func (b browser) waitServed(t *testing.T, app string, id uuid.UUID) {
	t.Helper()
	routed := within(appsReady, func() bool {
		r, err := b.send(http.MethodGet, appURL(app, "/.werbot/login?next=/"), nil)
		return err == nil && r.code == http.StatusFound
	})
	require.True(t, routed, "the front does not route %s", app)
	token := b.login(t, app, id)
	served := within(appsReady, func() bool {
		r, err := b.send(http.MethodGet, appURL(app, "/echo"), withApp(nil, token))
		return err == nil && r.code == http.StatusOK
	})
	require.True(t, served, "%s does not reach httpecho", app)
}

// openApp is the login code URL of resource id for state, from OpenApp as
// alice's browser session.
func openApp(t *testing.T, id uuid.UUID, state string) string {
	t.Helper()
	c := werbotv1connect.NewAppServiceClient(st.Edge.HTTP, st.Edge.BaseURL)
	res, err := c.OpenApp(t.Context(), connect.NewRequest(&werbotv1.OpenAppRequest{ResourceId: id.String(), Next: "/", State: state}))
	require.NoError(t, err)
	return res.Msg.GetUrl()
}

// setCookie is the value of the cookie name r sets; the test fails without one.
func setCookie(t *testing.T, r reply, name string) string {
	t.Helper()
	for _, c := range (&http.Response{Header: r.header}).Cookies() {
		if c.Name == name && c.Value != "" {
			return c.Value
		}
	}
	require.Failf(t, "no cookie", "the answer sets no %s", name)
	return ""
}
