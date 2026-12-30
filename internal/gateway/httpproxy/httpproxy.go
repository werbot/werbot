// Package httpproxy is the reverse proxy of an http session: it strips the
// headers and cookies an upstream could trust or a client must not pass,
// injects the session's credential, rewrites the upstream's redirects and
// cookies, and dials only through the session.
package httpproxy

import (
	"cmp"
	"context"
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

// Proxy is an http.Handler serving one session's requests to its upstream.
type Proxy struct {
	cfg      Config
	target   *url.URL // Upstream with the scheme the transport speaks
	origin   origin   // of the upstream, for Location
	strip    []string // StripExtra and the injected header names
	canon    bool     // every request path is canonical: a non-root upstream path
	inj      injected
	clientIP string
	guard    *dbproxy.Guard // checks every request and writes its querylog line
	t0       time.Time      // the proxy's start, the zero of the lines' times
	secrets  secretSet      // the credential values of the injection, for the log
	hidden   *secretSet     // for the answers: secrets of an agent's session, or a person's injected cookies, nil without any
	answers  *answerMask    // of an agent's or a filtered session; nil: the answers stream
	tr       *http.Transport
	rp       *httputil.ReverseProxy
}

// New is the proxy of s to cfg.Upstream. Every connection to the upstream
// goes through s.Dial (the pipeline's guarded dialer, 10 s timeout), unless
// cfg.Transport carries the requests; a session without one or without a Guard
// is refused. The error never contains the credential.
func New(s *gateway.Session, cfg Config) (*Proxy, error) {
	if s.Dial == nil {
		return nil, errors.New("httpproxy: the session has no dialer")
	}
	if cfg.Guard == nil {
		return nil, errors.New("httpproxy: the session has no guard")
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
	if target.Port() == site.DefaultPort(target.Scheme) { // Host without the default port; the dial adds it back
		target.Host = strings.TrimSuffix(target.Host, ":"+target.Port())
	}
	p := &Proxy{cfg: cfg, target: &target, canon: strings.Trim(target.Path, "/") != "", origin: originOf(&target), inj: inj,
		strip: slices.AppendSeq(slices.Clone(cfg.StripExtra), maps.Keys(inj.set)),
		guard: cfg.Guard, t0: time.Now(), secrets: newSecretSet(cfg, inj.cookies),
		answers: newAnswerMask(cfg.MaskJSON, cfg.Hooks).streaming(cfg.Stream)}
	if p.hidden = &p.secrets; !p.agent() {
		p.hidden = p.secrets.cookiesOnly()
	}
	if s.ClientIP.IsValid() {
		p.clientIP = s.ClientIP.String()
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: p.rewrite, Transport: p.transport(s.Dial, protocols), FlushInterval: -1,
		ModifyResponse: p.modifyResponse, ErrorHandler: p.failed,
		ErrorLog: log.New(io.Discard, "", 0), // the proxy does not log; errors answer 502
	}
	return p, nil
}

// transport is Config.Transport or, without one, a transport of the proxy that
// connects through dial: tr, which Close closes.
func (p *Proxy) transport(dial func(ctx context.Context, network, address string) (net.Conn, error), protocols *http.Protocols) http.RoundTripper {
	if p.cfg.Transport != nil {
		return p.cfg.Transport
	}
	p.tr = &http.Transport{
		DialContext: dial, TLSClientConfig: p.cfg.TLS,
		MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second, Protocols: protocols,
	}
	return p.tr
}

// agent reports whether the session is an agent's.
func (p *Proxy) agent() bool { return p.cfg.Hooks.Limits != nil }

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
	path      string // the canonical path; "": it goes out as sent
	text      string // the operation text of a checked request; "": not checked
	verdict   dbproxy.Verdict
	approved  bool // it goes out on an approval
	assertion string
	hidden    *secretSet // what the answer must not show: to an agent the credential and the assertion, to a person the renewed cookies of a credential; may be nil for a person
	err       string     // what the querylog line says went wrong
	denied    bool       // refused by the gateway: the line says deny
	frames    *frameConn // the frames of an upgraded connection
	held      int64      // the bytes its answer has of the session's answerBuffer
}

// deny marks the querylog line of a request the gateway refuses with msg.
func (in *inbound) deny(msg string) { in.err, in.denied = msg, true }

type inboundKey struct{}

// ServeHTTP proxies r to the upstream once it is admitted.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	in := &inbound{origin: origin{scheme: "http", host: r.Host}}
	w, r, done := p.logged(w, r, in)
	defer done()
	if !p.admit(w, r, in) || p.refuseFrames(w, r, in) {
		return
	}
	if r.TLS != nil {
		in.origin.scheme = "https"
	}
	if p.cfg.JWT {
		a, err := p.cfg.Assertion()
		if err != nil {
			in.err = errNotReady
			writeText(w, http.StatusServiceUnavailable, errNotReady)
			return
		}
		in.assertion = a
	}
	if !p.charge(w, in) {
		return
	}
	if in.hidden = p.hidden; p.agent() {
		in.hidden = in.hidden.with(in.assertion)
	}
	defer p.answers.release(in)
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), inboundKey{}, in)))
}

// rewrite builds the outbound request: the canonical path of a request that has one,
// the upstream URL and Host, the stripped headers and cookies, the
// X-Forwarded-* of the client, then the credential, SetHeaders and the
// assertion.
func (p *Proxy) rewrite(pr *httputil.ProxyRequest) {
	in := pr.In.Context().Value(inboundKey{}).(*inbound)
	if in.path != "" {
		pr.Out.URL.Path, pr.Out.URL.RawPath = in.path, ""
	}
	pr.Out.URL.Opaque = "" // the transport would send it in place of the path
	pr.SetURL(p.target)
	h := pr.Out.Header
	Strip(h, p.strip)
	Strip(pr.Out.Trailer, p.strip)
	if in.text != "" {
		p.rewriteChecked(pr, in)
	}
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
	for k, vs := range p.cfg.SetHeaders {
		h[k] = vs
	}
	if p.cfg.JWT {
		p.cfg.setAssertion(h, in.assertion)
	}
	p.answers.request(pr)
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

// modifyResponse masks the body and the headers for an agent and the renewed
// cookies of the credential for a person, keeps the gateway's cookies out of the
// browser and its mark off the application's answer, and sends redirects to the
// upstream's origin back to the client's.
func (p *Proxy) modifyResponse(resp *http.Response) error {
	in := resp.Request.Context().Value(inboundKey{}).(*inbound)
	if err := p.answers.of(in).apply(resp); err != nil {
		return err
	}
	in.hidden.headers(resp.Header) // before Location is written anew, which may escape a value
	dropWerbotSetCookies(resp.Header)
	dropMark(resp.Header)
	dropMark(resp.Trailer) // the names it announces; the values come with the end of the body
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if p.agent() {
			resp.Status = "" // ReverseProxy writes the application's text here, and the standard one without it
		}
		if rwc, ok := resp.Body.(io.ReadWriteCloser); ok { // an upgraded body is a ReadWriteCloser; its frames are activity, logged or not
			in.frames = &frameConn{ReadWriteCloser: rwc, ctx: resp.Request.Context(), touch: func() { gateway.Touch(resp.Request.Context()) }}
			resp.Body = in.frames
		}
	} else {
		resp.Body = &watchBody{ReadCloser: resp.Body, resp: resp, in: in}
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return nil
	}
	u, err := url.Parse(loc)
	if err != nil || originOf(u) != p.origin {
		return nil
	}
	u.Scheme, u.Host = in.origin.scheme, in.origin.host
	resp.Header.Set("Location", u.String())
	return nil
}

// Close closes the idle connections of the proxy's own transport and the Guard.
func (p *Proxy) Close() error {
	if p.tr != nil {
		p.tr.CloseIdleConnections()
	}
	p.guard.Close()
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
	return origin{scheme: scheme, host: net.JoinHostPort(strings.ToLower(u.Hostname()), cmp.Or(u.Port(), site.DefaultPort(scheme)))}
}
