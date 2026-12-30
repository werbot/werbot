package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/samlidp/samltest"
	"github.com/werbot/werbot/test/wildcard"
)

// Names of the clouds (never dialled) and a RelayState that a query escapes.
const (
	gcpEntity   = "https://gcp.example.test/saml"
	azureTenant = "11111111-2222-3333-4444-555555555555"
	azureEntity = "https://login.microsoftonline.com/" + azureTenant + "/"
	relayState  = "return=https%3A%2F%2Fconsole.example.test%2F&tab=a b+c"
)

// startServerOnly is a server with its owner alice and the gateway record "gw"
// with the apps domain, and no gateway process: nothing can use the tunnel.
// front only answers where the helpers of the apps stack look for a gateway.
func startServerOnly(t *testing.T) *appsStack {
	addr := freeAddr(t)
	return startServerAt(t, addr, addr)
}

// startServerAt is startServerOnly with the server on addr and its users on public: when
// that is another address, `werbot web` runs there and every client goes through it.
func startServerAt(t *testing.T, addr, public string) *appsStack {
	t.Helper()
	ctx := context.Background()
	pool, dbURL := dbtest.New(t)
	r := startRun(t, []string{"server"}, env(map[string]string{
		"WERBOT_DATABASE_URL": dbURL, "WERBOT_HTTP_ADDR": addr, "WERBOT_PUBLIC_URL": "http://" + public,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development",
	})).healthy(t)
	if public != addr {
		r = startRun(t, []string{"web"}, env(map[string]string{"WERBOT_HTTP_ADDR": public, // of the replica here, web does not read it
			"WERBOT_WEB_ADDR": public, "WERBOT_WEB_API_URL": r.api})).healthy(t)
	}

	hc, _ := jarClient(t, http.DefaultTransport)
	auth := werbotv1connect.NewAuthServiceClient(hc, r.api)
	setup := proto.CloneOf(ownerSetup)
	setup.Login, setup.Email = "alice", "alice@example.com"
	_, err := auth.Setup(ctx, connect.NewRequest(setup))
	require.NoError(t, err)
	me, err := auth.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	s := &stack{pool: pool, sys: dbtest.SystemPool(t, pool), url: r.api, server: r, alice: me.Msg.GetUser().GetId(), api: apiClients{
		res: werbotv1connect.NewResourceServiceClient(hc, r.api), acc: werbotv1connect.NewAccessServiceClient(hc, r.api),
		pol: werbotv1connect.NewPolicyServiceClient(hc, r.api), gws: werbotv1connect.NewGatewayServiceClient(hc, r.api),
	}}
	gw, err := s.api.gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	s.gatewayID = uuid.MustParse(gw.Msg.GetGateway().GetId())

	certPEM, keyPEM, err := wildcard.Pair(e2eAppsDomain, time.Now())
	require.NoError(t, err)
	_, err = s.api.gws.SetAppsDomain(ctx, connect.NewRequest(&werbotv1.SetAppsDomainRequest{
		GatewayId: s.gatewayID.String(), Domain: e2eAppsDomain, CertPem: string(certPEM), KeyPem: string(keyPEM)}))
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	front.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	front.StartTLS()
	t.Cleanup(front.Close)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(certPEM))
	return &appsStack{stack: s, roots: roots, web: hc, apps: werbotv1connect.NewAppServiceClient(hc, s.url),
		fronts: []string{front.Listener.Addr().String()}}
}

// addConsoleOf creates the console that signs in to c, bound to alice.
func (a *appsStack) addConsoleOf(t *testing.T, c *samlSP) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	name, typ, msg := "gcp", "gcp_console", proto.Message(&gcpconsolev1.Config{SpEntityId: c.entityID, AcsUrl: c.URL + "/acs"})
	if c.entityID == azureEntity {
		name, typ, msg = "azure", "azure_portal", &azureportalv1.Config{TenantId: azureTenant, AcsUrl: c.URL + "/acs"}
	}
	cfg, err := anypb.New(msg)
	require.NoError(t, err)
	res, err := a.api.res.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{Name: name, Type: typ, Config: cfg}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	_, err = a.api.acc.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.alice, ResourceId: id}))
	require.NoError(t, err)
	return uuid.MustParse(id)
}

// idpInfo is what an administrator reads to set up a cloud.
func (a *appsStack) idpInfo(t *testing.T) *werbotv1.GetSAMLIdPResponse {
	t.Helper()
	res, err := a.apps.GetSAMLIdP(context.Background(), connect.NewRequest(&werbotv1.GetSAMLIdPRequest{}))
	require.NoError(t, err)
	return res.Msg
}

// verifyEmail is alice proving her mailbox: the setup of the server does not.
func (a *appsStack) verifyEmail(t *testing.T) {
	t.Helper()
	_, err := a.sys.Exec(context.Background(), "UPDATE users SET email_verified_at = now() WHERE id = $1", a.alice)
	require.NoError(t, err)
}

// backdate makes alice's latest browser session ago old and returns when it
// started now.
func (a *appsStack) backdate(t *testing.T, ago time.Duration) (started time.Time) {
	t.Helper()
	require.NoError(t, a.sys.QueryRow(context.Background(), `UPDATE user_session SET created_at = date_trunc('second', now()) - $2::interval
		WHERE id = (SELECT id FROM user_session WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1) RETURNING created_at`, a.alice, ago).Scan(&started))
	return started
}

// consolePage is the page of the UI that the sign-in of a cloud ends on: it
// asks for the console the address names, with the request of the address.
func (a *appsStack) consolePage(t *testing.T, page *url.URL) *werbotv1.OpenConsoleRequest {
	t.Helper()
	require.Equal(t, a.url, page.Scheme+"://"+page.Host)
	parts := strings.Split(page.Path, "/") // /apps/<id>/console
	require.Len(t, parts, 4)
	require.Equal(t, "console", parts[3])
	return &werbotv1.OpenConsoleRequest{ResourceId: parts[2],
		InResponseTo: page.Query().Get("in_response_to"), RelayState: page.Query().Get("relay_state")}
}

// signInTo opens the console req with the browser session of apps, posts the
// form to the cloud and returns what the cloud verified. The assertion is
// issued now, lives five minutes and allows one minute of clock skew.
func signInTo(t *testing.T, apps werbotv1connect.AppServiceClient, c *samlSP, req *werbotv1.OpenConsoleRequest) arrival {
	t.Helper()
	before := time.Now().Truncate(time.Second)
	res, err := apps.OpenConsole(context.Background(), connect.NewRequest(req))
	require.NoError(t, err)
	post := res.Msg.GetPost()
	require.NotNil(t, post)
	require.Equal(t, c.URL+"/acs", post.GetAcsUrl())
	got := c.receive(t, post)
	assert.WithinRange(t, got.IssueInstant, before, time.Now())
	assert.Equal(t, time.Minute, got.IssueInstant.Sub(got.NotBefore))
	assert.Equal(t, 5*time.Minute, got.NotOnOrAfter.Sub(got.IssueInstant))
	assert.Equal(t, "urn:oasis:names:tc:SAML:2.0:ac:classes:PasswordProtectedTransport", got.AuthnContext)
	return got
}

// samlSP is the service provider of a console as a cloud runs it: it learns
// Werbot from its metadata, starts sign-ins and takes responses at /acs.
type samlSP struct {
	*httptest.Server
	entityID string

	mu      sync.Mutex
	idp     idpMetadata
	certs   []*x509.Certificate // of the metadata read last
	asked   string              // the id of the last request it sent
	arrived arrival
}

type idpMetadata struct {
	EntityID string   `xml:"entityID,attr"`
	Certs    []string `xml:"IDPSSODescriptor>KeyDescriptor>KeyInfo>X509Data>X509Certificate"`
	SSO      []struct {
		Binding  string `xml:"Binding,attr"`
		Location string `xml:"Location,attr"`
	} `xml:"IDPSSODescriptor>SingleSignOnService"`
}

// arrival is a response that the cloud verified: what the signature covers,
// the certificate of the metadata that verified it, and the form.
type arrival struct {
	samltest.Parsed
	cert                *x509.Certificate
	relayState          string
	samlResponse, plain string
}

func startSP(t *testing.T, entityID string) *samlSP {
	t.Helper()
	c := &samlSP{entityID: entityID}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", c.start)
	mux.HandleFunc("POST /acs", c.acs)
	c.Server = httptest.NewTLSServer(mux)
	t.Cleanup(c.Close)
	return c
}

// learn reads the metadata of Werbot, as a cloud does when an administrator
// gives it the address.
func (c *samlSP) learn(t *testing.T, metadataURL string) {
	t.Helper()
	res := do(t, http.DefaultClient, http.MethodGet, metadataURL, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	var md idpMetadata
	require.NoError(t, xml.Unmarshal([]byte(res.Body), &md))
	certs := make([]*x509.Certificate, len(md.Certs))
	for i, b64 := range md.Certs {
		der, err := base64.StdEncoding.DecodeString(b64)
		require.NoError(t, err)
		certs[i], err = x509.ParseCertificate(der)
		require.NoError(t, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.idp, c.certs = md, certs
}

// start sends the browser to Werbot with an authentication request.
func (c *samlSP) start(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = "_" + uuid.NewString()
	var sso string
	for _, s := range c.idp.SSO {
		if strings.HasSuffix(s.Binding, "HTTP-Redirect") {
			sso = s.Location
		}
	}
	doc := samltest.AuthnRequest(c.asked, c.entityID, c.URL+"/acs")
	http.Redirect(w, r, sso+"?"+samltest.RedirectParams(doc, relayState).Encode(), http.StatusFound)
}

// acs takes a response that a certificate of the metadata verifies.
func (c *samlSP) acs(w http.ResponseWriter, r *http.Request) {
	form := r.PostFormValue("SAMLResponse")
	doc, err := base64.StdEncoding.DecodeString(form)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cert := range c.certs {
		if p, verr := samltest.Check(doc, cert); err == nil && verr == nil {
			c.arrived = arrival{Parsed: p, cert: cert, relayState: r.PostFormValue("RelayState"), samlResponse: form, plain: string(doc)}
			return
		}
	}
	http.Error(w, "not verified", http.StatusUnauthorized)
}

// receive is the browser posting the form of the console page to the cloud.
func (c *samlSP) receive(t *testing.T, post *werbotv1.ConsolePost) arrival {
	t.Helper()
	res, err := c.Client().PostForm(post.GetAcsUrl(), url.Values{ //nolint:noctx // test browser
		"SAMLResponse": {post.GetSamlResponse()}, "RelayState": {post.GetRelayState()}})
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusOK, res.StatusCode, "the cloud verifies the response")
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.arrived
}

// redirected is a sign-in that starts at the cloud, followed by the browser b
// through Werbot up to the page of the UI.
func (c *samlSP) redirected(t *testing.T, b *http.Client) *url.URL {
	t.Helper()
	noFollow := *b
	noFollow.Transport = c.Client().Transport // trusts the cloud; Werbot is plain http
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res := do(t, &noFollow, http.MethodGet, location(t, &noFollow, c.URL+"/login").String(), nil)
	require.Equal(t, http.StatusSeeOther, res.StatusCode)
	page, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	return page
}

// request is the id of the last request sp sent.
func (c *samlSP) request() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked
}
