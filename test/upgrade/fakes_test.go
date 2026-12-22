//go:build upgrade

package upgrade

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Names of the fakes: the service fakes of docker-compose.reseal.yaml passes
// their TLS connections on to the test process.
const (
	mcpHost    = "mcp.werbot.test"
	idpHost    = "idp.werbot.test"
	hookHost   = "hook.werbot.test"
	hook2Host  = "hook2.werbot.test"
	llmHost    = "llm.werbot.test"
	publicHost = "werbot:8080" // WERBOT_PUBLIC_URL of the stand
	llmKey     = "upgrade-llm-key"
	llmAnswer  = "It deletes one directory."
)

// fakes are the outside services of the sealed secrets, in the test process.
type fakes struct {
	dir   string // STAND_DIR: mounted into the containers as /stand
	ca    string // the PEM of the CA of every fake
	addr  string // where the test itself reaches the fakes
	roots *x509.CertPool

	idp         *oidctest.OP
	auth        *mcptest.AuthServer // of the upstream
	upstream    *mcptest.Upstream
	hook, hook2 *p3stand.Receiver // of the first and the second organization
	explained   atomic.Int32      // completions asked with llmKey
}

// startFakes serves the fakes where only this host and its containers reach
// them (hostGateway) and writes STAND_DIR.
func startFakes(t *testing.T) *fakes {
	t.Helper()
	f := &fakes{dir: t.TempDir(), roots: x509.NewCertPool(), hook: &p3stand.Receiver{}, hook2: &p3stand.Receiver{}}
	require.NoError(t, os.Chmod(f.dir, 0o755)) //nolint:gosec // containers of other users read the CA
	hosts := []string{mcpHost, idpHost, hookHost, hook2Host, llmHost}
	require.NoError(t, p3stand.WriteCerts(f.dir, hosts...))
	var err error
	f.ca, err = p3stand.CAPEM(f.dir)
	require.NoError(t, err)
	require.True(t, f.roots.AppendCertsFromPEM([]byte(f.ca)))
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	for _, h := range hosts {
		one, err := p3stand.ServerTLS(f.dir, h)
		require.NoError(t, err)
		cfg.Certificates = append(cfg.Certificates, one.Certificates...)
	}

	f.idp = oidctest.NewOP(t)
	f.idp.URL = "https://" + idpHost
	f.auth = mcptest.NewAuthServer(t)
	f.auth.URL = "https://" + mcpHost
	f.auth.Set(func(c *mcptest.AuthConfig) { c.DCR = true }) // the public URL is http: no client metadata document
	var upstream http.Handler
	f.upstream, upstream = mcptest.NewHandler(mcptest.Options{})
	mcp := http.NewServeMux()
	mcp.Handle("/mcp", upstream)
	mcp.Handle("/", f.auth.Config.Handler)
	byHost := map[string]http.Handler{mcpHost: mcp, idpHost: f.idp.Config.Handler, hookHost: f.hook, hook2Host: f.hook2, llmHost: http.HandlerFunc(f.complete)}

	ln, err := tls.Listen("tcp", net.JoinHostPort(hostGateway(t), "0"), cfg)
	require.NoError(t, err)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := byHost[strings.TrimSuffix(r.Host, ":443")]; ok {
			h.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	f.addr = ln.Addr().String()
	f.write(t, "proxy.conf", fmt.Sprintf("events {}\nstream { server { listen 443; proxy_pass host.docker.internal:%d; } }\n", ln.Addr().(*net.TCPAddr).Port))
	return f
}

// hostGateway is the address of this host that containers reach as
// host.docker.internal (host-gateway) and other hosts do not: OrbStack passes
// it on to the loopback address, on Linux it is the gateway of the docker
// network bridge.
func hostGateway(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		return "127.0.0.1"
	}
	out, err := exec.CommandContext(t.Context(), "docker", "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{println .Gateway}}{{end}}").Output()
	require.NoError(t, err, "docker network inspect bridge")
	for _, field := range strings.Fields(string(out)) {
		if addr, err := netip.ParseAddr(field); err == nil && addr.Is4() && addr.IsPrivate() {
			return field
		}
	}
	t.Fatalf("the docker network bridge has no private IPv4 gateway (%q): the fakes have no address that only containers reach", out)
	return ""
}

// write puts a file into STAND_DIR, readable for every user of a container.
func (f *fakes) write(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644)) //nolint:gosec // see above
}

// complete is the LLM: it answers llmAnswer to whoever has llmKey.
func (f *fakes) complete(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+llmKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.explained.Add(1)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"model": "fake",
		"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": llmAnswer}}}})
}

// browser is a web browser on the stand's networks: publicHost is a server
// of the stand, every other name a fake. It keeps the cookies of the server;
// a cookie jar would not send Secure ones over the stand's plain http.
type browser struct {
	next    http.RoundTripper
	cookies map[string]string
}

// browser opens a browser on service with the session cookie ("" for none).
func (s *stand) browser(t *testing.T, f *fakes, service, cookie string) *browser {
	t.Helper()
	server := s.addr(t, service, 8080)
	b := &browser{cookies: map[string]string{}, next: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: f.roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			to := f.addr
			if addr == publicHost {
				to = server
			}
			return (&net.Dialer{}).DialContext(ctx, network, to)
		}}}
	if cookie != "" {
		b.cookies[sessionCookie] = cookie
	}
	return b
}

func (b *browser) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != publicHost {
		return b.next.RoundTrip(r)
	}
	r = r.Clone(r.Context())
	for name, value := range b.cookies {
		r.AddCookie(&http.Cookie{Name: name, Value: value}) //nolint:gosec // a request cookie has no attributes
	}
	res, err := b.next.RoundTrip(r)
	if err == nil {
		for _, c := range res.Cookies() {
			b.cookies[c.Name] = c.Value
		}
	}
	return res, err
}

// visit follows every redirect from u and returns the last page and its status.
func (b *browser) visit(t *testing.T, u string) (*url.URL, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	require.NoError(t, err)
	res, err := (&http.Client{Transport: b, Timeout: 30 * time.Second}).Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	return res.Request.URL, res.StatusCode
}

// signIn signs in through the identity provider idp on service and returns
// the session cookie; without one, page says where the browser ended.
func (s *stand) signIn(t *testing.T, f *fakes, service, idp string) (cookie, page string) {
	t.Helper()
	b := s.browser(t, f, service, "")
	u, status := b.visit(t, "http://"+publicHost+"/api/oidc/"+idp+"/start")
	return b.cookies[sessionCookie], fmt.Sprintf("%d %s", status, strings.TrimPrefix(u.String(), "http://"+publicHost))
}
