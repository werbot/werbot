// Package httpsfront is the gateway's https entry for web applications. It
// terminates TLS with the pool's certificate, routes a host under the apps
// domain to its resource, runs the login under /.werbot/ and hands requests
// with an app session cookie to the resource's gateway http session.
//
// The package does not import internal/gateway: the gateway implements
// Control and Sessions.
package httpsfront

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	// CookieName holds the app session token in the browser.
	CookieName = "__Host-werbot_app"
	// StateCookie binds a login to the browser that started it.
	StateCookie = "__Host-werbot_state"
	// CertRefresh is how often the pool certificate is fetched again.
	CertRefresh = time.Minute
	// StateTTL is the lifetime of the state cookie.
	StateTTL = 60 * time.Second
)

// Errors of Sessions.Open the front maps to answers; their texts are the
// answer bodies.
var (
	ErrDenied   = errors.New("werbot: access denied")
	ErrNotReady = errors.New("werbot: gateway is not ready, try again later")
	ErrBusy     = errors.New("werbot: gateway is busy, try again later")
	// ErrLogout is the cause a session ends with on /.werbot/logout.
	ErrLogout = errors.New("app logout")
)

// Route is the resource a host label names.
type Route struct {
	ResourceID uuid.UUID
	Name       string
}

// Redeem is a login code the browser brings back from Werbot.
type Redeem struct {
	Code, State string
	ResourceID  uuid.UUID
	ClientIP    netip.Addr
}

// Control is the Werbot server as the front sees it.
type Control interface {
	// TLS is the apps domain of the pool and its certificate.
	TLS(ctx context.Context) (TLSState, error)
	// RedeemAppCode spends a login code for an app session token.
	RedeemAppCode(ctx context.Context, r Redeem) (token string, expires time.Time, err error)
}

// Session is a live gateway http session of one app token.
type Session struct {
	Handler http.Handler // nil when the session started without a handler
	Done    <-chan struct{}
	End     func(cause error)
}

// Sessions opens gateway http sessions; errors wrap ErrDenied, ErrNotReady or
// ErrBusy.
type Sessions interface {
	Open(ctx context.Context, rt Route, token string, ip netip.Addr) (Session, error)
}

// Front is the https entry of one gateway.
type Front struct {
	ctl      Control
	sessions Sessions
	route    func(label string) (Route, bool)
	log      *slog.Logger
	now      func() time.Time
	base     context.Context // Serve's context: sessions outlive requests

	cert     atomic.Pointer[certState]
	certMu   sync.Mutex
	certNext time.Time

	liveMu sync.Mutex
	live   map[sessionKey]*entry
}

// New is a front whose hosts route through route.
func New(ctl Control, s Sessions, route func(label string) (Route, bool), logger *slog.Logger) *Front {
	return &Front{ctl: ctl, sessions: s, route: route, log: logger, now: time.Now, live: map[sessionKey]*entry{}}
}

// Serve answers https on ln until ctx ends; the first certificate load runs
// before the first connection.
func (f *Front) Serve(ctx context.Context, ln net.Listener) error {
	f.base = ctx
	f.certNext = f.now().Add(CertRefresh)
	f.refreshCert(ctx)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	srv := &http.Server{
		Handler:           f,
		Protocols:         &protocols,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: f.getCertificate},
		MaxHeaderBytes:    64 << 10,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(f.log.Handler(), slog.LevelDebug),
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ServeHTTP routes the host, serves /.werbot/ itself and hands the rest to
// the session of the app cookie.
func (f *Front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	st := f.cert.Load()
	if st == nil {
		http.Error(w, ErrNotReady.Error(), http.StatusServiceUnavailable)
		return
	}
	rt, ok := f.routeHost(r.Host, st.domain)
	if !ok {
		http.Error(w, "werbot: unknown application", http.StatusNotFound)
		return
	}
	if sub, ok := namespace(r.URL.Path); ok {
		f.serveWerbot(w, r, sub, rt, st)
		return
	}
	f.serveApp(w, r, rt)
}

// serveApp sends the request to the app session of the cookie; without one
// a browser goes to the login and any other client gets 401.
func (f *Front) serveApp(w http.ResponseWriter, r *http.Request, rt Route) {
	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/.werbot/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		http.Error(w, "werbot: authentication required", http.StatusUnauthorized)
		return
	}
	s, err := f.session(r.Context(), rt, c.Value, clientIP(r))
	if err != nil {
		openError(w, err)
		return
	}
	s.Handler.ServeHTTP(w, r)
}

// openError answers a failed session open.
func openError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrDenied):
		http.Error(w, ErrDenied.Error(), http.StatusForbidden)
	case errors.Is(err, ErrBusy):
		http.Error(w, ErrBusy.Error(), http.StatusServiceUnavailable)
	default:
		http.Error(w, ErrNotReady.Error(), http.StatusServiceUnavailable)
	}
}

// clientIP is the peer address: the front is the edge.
func clientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}
