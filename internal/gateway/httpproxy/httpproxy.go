// Package httpproxy is the reverse proxy of an http session: it strips the
// headers and cookies an upstream could trust or a client must not pass,
// injects the session's credential, rewrites the upstream's redirects and
// cookies, and dials only through the session.
package httpproxy

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// AssertionHeader carries the Werbot JWT of the user to the upstream.
const AssertionHeader = "X-Werbot-Jwt-Assertion"

// Answers of the proxy itself.
const (
	errAmbiguousPath = "werbot: ambiguous path"
	errNotReady      = "werbot: gateway is not ready, try again later"
	errUnavailable   = "werbot: upstream unavailable"
)

// Config configures the proxy of one session.
type Config struct {
	Upstream  *url.URL    // from site.Upstream: https, http or h2c, with an explicit port
	TLS       *tls.Config // of an https upstream (UpstreamTLS); nil: verified against the system roots
	Injection Injection
	// JWT sets AssertionHeader to the value of Assertion on every request;
	// an Assertion error answers 503 without calling the upstream.
	JWT       bool
	Assertion func() (string, error)
	// PassAuthorization lets the client's Authorization through, except a
	// local port token; an injected credential replaces it.
	PassAuthorization bool
	StripExtra        []string // headers stripped besides DefaultStrip
	// Guard is the L3 guard of the session: with one, an ambiguous path is
	// refused and the upstream gets the canonical path; nil (L2): the path
	// passes as sent, unless Upstream has a path other than "/": then it is
	// canonical too, so a request never leaves that path. Close closes it.
	// Without a Guard a session that has a recording gets a log-only one.
	Guard *dbproxy.Guard
	// LogBodies puts the request body in its querylog line (JSON and form
	// keys named password, secret, token or key and the session's credential
	// values masked; at most MaxLogBody).
	LogBodies bool
	// AllowWebSocket lets a WebSocket upgrade through (site allow_websocket);
	// without it the upgrade is refused before the upstream is called.
	AllowWebSocket bool
}

// Proxy is an http.Handler serving one session's requests to its upstream.
type Proxy struct {
	cfg      Config
	target   *url.URL // Upstream with the scheme the transport speaks
	origin   origin   // of the upstream, for Location
	strip    []string // StripExtra and the injected header names
	canon    bool     // request paths are canonical: a Guard or a non-root upstream path
	inj      injected
	clientIP string
	guard    *dbproxy.Guard // writes the querylog line of every request; nil: none
	t0       time.Time      // the proxy's start, the zero of the lines' times
	secrets  []string       // the credential values of the injection
	// longestSecret is the length of the longest credential value: the
	// logged body is read that far past MaxLogBody so a value at the cut is masked whole.
	longestSecret int
	tr            *http.Transport
	rp            *httputil.ReverseProxy
}

// New is the proxy of s to cfg.Upstream. Every connection to the upstream
// goes through s.Dial (the pipeline's guarded dialer, 10 s timeout); a
// session without one is refused. The error never contains the credential.
func New(s *gateway.Session, cfg Config) (*Proxy, error) {
	if s.Dial == nil {
		return nil, errors.New("httpproxy: the session has no dialer")
	}
	if cfg.JWT && cfg.Assertion == nil {
		return nil, errors.New("httpproxy: jwt needs an assertion")
	}
	inj, err := cfg.Injection.prepare()
	if err != nil {
		return nil, err
	}
	target := *cfg.Upstream
	protocols, err := protocolsOf(&target)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		DialContext: s.Dial, TLSClientConfig: cfg.TLS,
		MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second, Protocols: protocols,
	}
	if target.Port() == defaultPort(target.Scheme) { // Host without the default port; the dial adds it back
		target.Host = strings.TrimSuffix(target.Host, ":"+target.Port())
	}
	p := &Proxy{cfg: cfg, target: &target, canon: cfg.Guard != nil || strings.Trim(target.Path, "/") != "", origin: originOf(&target), inj: inj, tr: tr,
		strip: slices.AppendSeq(slices.Clone(cfg.StripExtra), maps.Keys(inj.set))}
	p.initLog(s)
	if s.ClientIP.IsValid() {
		p.clientIP = s.ClientIP.String()
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: p.rewrite, Transport: tr, FlushInterval: -1,
		ModifyResponse: p.modifyResponse, ErrorHandler: unavailable,
		ErrorLog: log.New(io.Discard, "", 0), // the proxy does not log; errors answer 502
	}
	return p, nil
}

// protocolsOf are the protocols the transport speaks to target by its
// scheme: HTTP/1 and HTTP/2 to https, HTTP/1 to http, unencrypted HTTP/2
// to h2c, whose scheme it sets to http.
func protocolsOf(target *url.URL) (*http.Protocols, error) {
	p := new(http.Protocols)
	switch target.Scheme {
	case site.SchemeHTTPS:
		p.SetHTTP1(true)
		p.SetHTTP2(true)
	case site.SchemeHTTP:
		p.SetHTTP1(true)
	case site.SchemeH2C:
		target.Scheme = site.SchemeHTTP
		p.SetUnencryptedHTTP2(true)
	default:
		return nil, fmt.Errorf("httpproxy: unsupported upstream scheme %q", target.Scheme)
	}
	return p, nil
}

// inbound is what a request carries from ServeHTTP to the rewrites.
type inbound struct {
	origin    origin // the client's
	path      string // the canonical path when Proxy.canon
	assertion string
	err       string     // what the querylog line says went wrong
	frames    *frameConn // the frames of an upgraded connection
}

type inboundKey struct{}

// ServeHTTP proxies r to the upstream.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	in := &inbound{origin: origin{scheme: "http", host: r.Host}}
	if p.guard != nil {
		var done func()
		w, r, done = p.logged(w, r, in)
		defer done()
	}
	if in.err = p.refusal(r); in.err != "" {
		http.Error(w, in.err, http.StatusForbidden)
		return
	}
	if p.canon {
		var ok bool
		if in.path, ok = CanonicalPath(r.URL.EscapedPath()); !ok {
			in.err = errAmbiguousPath
			http.Error(w, errAmbiguousPath, http.StatusBadRequest)
			return
		}
	}
	if r.TLS != nil {
		in.origin.scheme = "https"
	}
	if p.cfg.JWT {
		a, err := p.cfg.Assertion()
		if err != nil {
			in.err = errNotReady
			http.Error(w, errNotReady, http.StatusServiceUnavailable)
			return
		}
		in.assertion = a
	}
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), inboundKey{}, in)))
}

// rewrite builds the outbound request: the canonical path (Proxy.canon),
// the upstream URL and Host, the stripped headers and cookies, the
// X-Forwarded-* of the client, then the credential and the assertion.
func (p *Proxy) rewrite(pr *httputil.ProxyRequest) {
	in := pr.In.Context().Value(inboundKey{}).(*inbound)
	if p.canon {
		pr.Out.URL.Path, pr.Out.URL.RawPath = in.path, ""
	}
	pr.SetURL(p.target)
	h := pr.Out.Header
	Strip(h, p.strip)
	rewriteCookies(h, p.inj.cookies)
	if !p.cfg.PassAuthorization || localToken(h.Values("Authorization")) {
		h.Del("Authorization")
	}
	p.rewriteOrigin(pr)
	pr.SetXForwarded()
	if p.clientIP != "" {
		h.Set("X-Forwarded-For", p.clientIP)
	}
	for k, vs := range p.inj.set {
		h[k] = vs
	}
	if p.cfg.JWT {
		h.Set(AssertionHeader, in.assertion)
	}
}

// localToken reports whether an Authorization value is a bearer token of
// a werbot connect local port ("wls_…"), which never reaches the upstream.
func localToken(values []string) bool {
	for _, v := range values {
		if f := strings.Fields(v); len(f) > 1 && strings.EqualFold(f[0], "Bearer") && strings.HasPrefix(f[1], "wls_") {
			return true
		}
	}
	return false
}

// modifyResponse keeps the gateway's cookies out of the browser and sends
// redirects to the upstream's origin back to the client's.
func (p *Proxy) modifyResponse(resp *http.Response) error {
	dropWerbotSetCookies(resp.Header)
	if in := resp.Request.Context().Value(inboundKey{}).(*inbound); resp.StatusCode == http.StatusSwitchingProtocols {
		if rwc, ok := resp.Body.(io.ReadWriteCloser); ok && p.guard != nil { // an upgraded body is a ReadWriteCloser
			in.frames = &frameConn{ReadWriteCloser: rwc}
			resp.Body = in.frames
		}
	} else if p.guard != nil {
		resp.Body = &watchBody{ReadCloser: resp.Body, ctx: resp.Request.Context(), in: in}
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return nil
	}
	u, err := url.Parse(loc)
	if err != nil || originOf(u) != p.origin {
		return nil
	}
	client := resp.Request.Context().Value(inboundKey{}).(*inbound).origin
	u.Scheme, u.Host = client.scheme, client.host
	resp.Header.Set("Location", u.String())
	return nil
}

// unavailable answers 502 for any upstream failure; the error is not
// shown nor logged (it names only the upstream address).
func unavailable(w http.ResponseWriter, r *http.Request, _ error) {
	r.Context().Value(inboundKey{}).(*inbound).err = errUnavailable
	http.Error(w, errUnavailable, http.StatusBadGateway)
}

// Close closes the idle upstream connections and the Guard.
func (p *Proxy) Close() error {
	p.tr.CloseIdleConnections()
	if p.guard != nil {
		p.guard.Close()
	}
	return nil
}

// origin is the scheme and host:port of a URL, lower case, the port
// explicit; zero for a relative URL.
type origin struct{ scheme, host string }

func originOf(u *url.URL) origin {
	if u.Host == "" {
		return origin{}
	}
	scheme := strings.ToLower(u.Scheme)
	return origin{scheme: scheme, host: net.JoinHostPort(strings.ToLower(u.Hostname()), cmp.Or(u.Port(), defaultPort(scheme)))}
}

// defaultPort is the port of a scheme the transport speaks: 443 for https,
// else 80.
func defaultPort(scheme string) string {
	if scheme == site.SchemeHTTPS {
		return "443"
	}
	return "80"
}
