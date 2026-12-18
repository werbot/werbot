package app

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
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// e2eAppsDomain is the apps domain of the pool "gw" in the apps e2e tests.
const e2eAppsDomain = "apps.test"

// appsStack is the e2e stack whose pool "gw" has the apps domain apps.test
// with a certificate of a CA made in the test, and gateway instances run
// from WERBOT_GATEWAY_* with WERBOT_GATEWAY_HTTPS_ADDR set (fronts).
type appsStack struct {
	*stack
	roots  *x509.CertPool
	fronts []string     // the https front of each instance, host:port
	web    *http.Client // alice's cookie client
	apps   werbotv1connect.AppServiceClient
}

// startApps starts the stack, sets the apps domain and runs the first
// instance with an https front on the join token's second use.
func startApps(t *testing.T) *appsStack {
	t.Helper()
	s, hc := startStackEnv(t, nil)
	certPEM, keyPEM, roots := appsCert(t)
	_, err := s.api.gws.SetAppsDomain(context.Background(), connect.NewRequest(&werbotv1.SetAppsDomainRequest{
		GatewayId: s.gatewayID.String(), Domain: e2eAppsDomain, CertPem: string(certPEM), KeyPem: string(keyPEM)}))
	require.NoError(t, err)
	a := &appsStack{stack: s, roots: roots, web: hc, apps: werbotv1connect.NewAppServiceClient(hc, s.url)}
	a.runFront(t, s.token)
	return a
}

// appsCert is a wildcard certificate for *.apps.test with its key and the
// pool of the CA made in the test that issued it.
func appsCert(t *testing.T) (certPEM, keyPEM []byte, roots *x509.CertPool) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		return k
	}
	caKey, key := newKey(), newKey()
	now := time.Now()
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "apps e2e CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "*." + e2eAppsDomain},
		DNSNames: []string{"*." + e2eAppsDomain}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	roots = x509.NewCertPool()
	roots.AddCert(ca)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), roots
}

// runFront runs a gateway instance of "gw" enrolling with token, configured
// as the gateway command reads it (LoadConfig of WERBOT_GATEWAY_* with
// WERBOT_GATEWAY_HTTPS_ADDR) and started with Run, until the test cleanup.
func (a *appsStack) runFront(t *testing.T, token string) {
	t.Helper()
	https := freeAddr(t)
	cfg, err := gateway.LoadConfig(nil, env(map[string]string{
		"WERBOT_GATEWAY_SERVER_URL": a.url, "WERBOT_GATEWAY_JOIN_TOKEN": token, "WERBOT_GATEWAY_DATA_DIR": t.TempDir(),
		"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0", "WERBOT_GATEWAY_HTTPS_ADDR": https,
		"WERBOT_GATEWAY_NAME": "apps-" + uuid.NewString()[:8], "WERBOT_GATEWAY_DRAIN_TIMEOUT": "1s",
	}))
	require.NoError(t, err)
	require.Equal(t, https, cfg.HTTPSAddr)
	require.NoError(t, runUntilUp(t, func(ctx context.Context, reg *metrics.Registry) error {
		cfg.Metrics = reg
		return gateway.Run(ctx, cfg, slog.New(slog.DiscardHandler))
	}))
	a.fronts = append(a.fronts, https)
}

// newJoinToken is a new one-use join token of "gw".
func (a *appsStack) newJoinToken(t *testing.T) string {
	t.Helper()
	tok, err := a.api.gws.CreateJoinToken(context.Background(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{
		GatewayId: a.gatewayID.String(), MaxUses: 1}))
	require.NoError(t, err)
	return tok.Msg.GetToken()
}

// addSite creates a site resource of "gw" bound to alice and waits until
// front 0 routes its host.
func (a *appsStack) addSite(t *testing.T, name string, cfg *sitev1.Config) uuid.UUID {
	t.Helper()
	id := a.createResource(t, a.gatewayID, name, "site", cfg, "", true)
	b := a.browser(t, 0, nil)
	require.Eventually(t, func() bool {
		res, err := b.Get("https://" + name + "." + e2eAppsDomain + "/") //nolint:noctx // test browser
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusServiceUnavailable
	}, 15*time.Second, 50*time.Millisecond, "front 0 routes %s", name)
	return id
}

// browser is an HTTP/1.1 client of front i with jar (nil: a new one): every
// *.apps.test host dials that front, which it trusts by the test CA. It
// does not follow redirects; it sends Accept: text/html as a browser does.
func (a *appsStack) browser(t *testing.T, i int, jar http.CookieJar) *http.Client {
	t.Helper()
	if jar == nil {
		var err error
		jar, err = cookiejar.New(nil)
		require.NoError(t, err)
	}
	front := a.fronts[i]
	var d net.Dialer
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: a.roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, _ := net.SplitHostPort(addr); strings.HasSuffix(host, "."+e2eAppsDomain) {
				addr = front
			}
			return d.DialContext(ctx, network, addr)
		}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Jar: jar, Timeout: 10 * time.Second, Transport: htmlAccept{tr},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// h2 is b over HTTP/2, as a gRPC client: same front and jar, no Accept.
func h2(t *testing.T, b *http.Client) *http.Client {
	t.Helper()
	tr := b.Transport.(htmlAccept).rt.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = true
	t.Cleanup(tr.CloseIdleConnections)
	c := *b
	c.Transport = tr
	return &c
}

// htmlAccept sends Accept: text/html unless the request sets one.
type htmlAccept struct{ rt http.RoundTripper }

func (h htmlAccept) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Accept") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("Accept", "text/html")
	}
	return h.rt.RoundTrip(r)
}

// signIn signs b in to the application at host as alice: the front sends
// the browser to Werbot with a state, Werbot (OpenApp) answers with the
// callback, whose cookie the front sets. It returns the URL the callback
// sends the browser to; no session is open on the front yet.
func (a *appsStack) signIn(t *testing.T, b *http.Client, host string) string {
	t.Helper()
	res := do(t, b, http.MethodGet, "https://"+host+"/", nil)
	require.Equal(t, http.StatusFound, res.StatusCode, "a browser without a session goes to the login")
	res = do(t, b, http.MethodGet, "https://"+host+res.Header.Get("Location"), nil)
	require.Equal(t, http.StatusFound, res.StatusCode)
	open, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	parts := strings.Split(open.Path, "/") // /apps/<id>/open
	require.Len(t, parts, 4)
	got, err := a.apps.OpenApp(context.Background(), connect.NewRequest(&werbotv1.OpenAppRequest{
		ResourceId: parts[2], Next: open.Query().Get("next"), State: open.Query().Get("state")}))
	require.NoError(t, err)
	res = do(t, b, http.MethodGet, got.Msg.GetUrl(), nil)
	require.Equal(t, http.StatusSeeOther, res.StatusCode, "the callback sets the app cookie")
	return "https://" + host + res.Header.Get("Location")
}

// login is signIn and the first request after it, which opens the session
// on the front; it returns the answer.
func (a *appsStack) login(t *testing.T, b *http.Client, host string) reply {
	t.Helper()
	next := a.signIn(t, b, host)
	var res reply
	require.Eventually(t, func() bool { // the binding reaches the front's snapshot after the route
		res = do(t, b, http.MethodGet, next, nil)
		return res.StatusCode != http.StatusForbidden
	}, 10*time.Second, 50*time.Millisecond)
	return res
}

// clearedAppCookie is the Set-Cookie that deletes the app cookie.
const clearedAppCookie = httpsfront.CookieName + "=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax"

// requireEnded waits until front i answers the dead app cookie value as an
// ended app session (it first drains: 503 meanwhile): a navigation goes to
// the login of its path, any other request gets 401; both clear the cookie.
func (a *appsStack) requireEnded(t *testing.T, i int, host, cookie string) {
	t.Helper()
	c, u := a.browser(t, i, nil), "https://"+host+"/dash?x=1"
	h := http.Header{"Cookie": {httpsfront.CookieName + "=" + cookie}}
	var res reply
	require.Eventually(t, func() bool {
		res = do(t, c, http.MethodGet, u, h)
		return res.StatusCode != http.StatusServiceUnavailable
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, http.StatusFound, res.StatusCode, "a navigation with the dead cookie goes to the login")
	assert.Equal(t, "/.werbot/login?next="+url.QueryEscape("/dash?x=1"), res.Header.Get("Location"))
	assert.Contains(t, res.Header.Values("Set-Cookie"), clearedAppCookie)
	h.Set("Accept", "*/*")
	res = do(t, c, http.MethodGet, u, h)
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "any other request with the dead cookie")
	assert.Equal(t, "werbot: authentication required\n", res.Body)
	assert.Contains(t, res.Header.Values("Set-Cookie"), clearedAppCookie)
}

// reply is an answer of do; its body is read and closed.
type reply struct {
	StatusCode int
	Header     http.Header
	Body       string
}

// do sends a request of b.
func do(t *testing.T, b *http.Client, method, u string, h http.Header) reply {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, u, nil)
	require.NoError(t, err)
	for k, vs := range h {
		req.Header[k] = vs
	}
	res, err := b.Do(req)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return reply{StatusCode: res.StatusCode, Header: res.Header, Body: string(body)}
}

// lastSession waits for a session of front on resource and returns the id
// of the latest.
func (a *appsStack) lastSession(t *testing.T, front string, resource uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, a.pool.QueryRow(context.Background(), `SELECT id FROM session WHERE front = $1 AND resource_id = $2
			ORDER BY started_at DESC LIMIT 1`, front, resource).Scan(&id))
	}, 10*time.Second, 50*time.Millisecond)
	return id
}
