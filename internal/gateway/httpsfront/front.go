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

	"github.com/werbot/werbot/internal/platform/logging"
)

const (
	// Name is the front's name in the sessions it opens.
	Name = "https"
	// CookieName holds the app session token in the browser.
	CookieName = "__Host-werbot_app"
	// StateCookie binds a login to the browser that started it.
	StateCookie = "__Host-werbot_state"
	// CertRefresh is how often the pool certificate is fetched again.
	CertRefresh = time.Minute
	// CertRetry is how soon a failed certificate load runs again.
	CertRetry = 10 * time.Second
	// StateTTL is the lifetime of the state cookie.
	StateTTL = 60 * time.Second
	// CheckTTL is how long a live session goes on after the start of its last
	// check on the server; a request starts the next one ahead of time, from
	// checkAhead on.
	CheckTTL   = 30 * time.Second
	checkAhead = CheckTTL / 2
	// aheadPause is the least time from the start of a check ahead of time
	// that failed to the start of the next one.
	aheadPause = time.Second
)

// Errors of Sessions.Open the front maps to answers; their texts are the
// answer bodies.
var (
	ErrDenied   = errors.New("werbot: access denied")
	ErrNotReady = errors.New("werbot: gateway is not ready, try again later")
	ErrBusy     = errors.New("werbot: gateway is busy, try again later")
	// ErrTooManySessions: the user is at the limit of sessions of one user.
	ErrTooManySessions = errors.New("werbot: you have too many open sessions on this gateway, close some and try again")
	// ErrLogout is the cause a session ends with on /.werbot/logout.
	ErrLogout = errors.New("app logout")
	// ErrAppSessionEnded: the server no longer has the app session of a
	// token (logged out, terminated, expired, unknown to this pool, or its
	// member or agent run may no longer act). An open or a check answers
	// it; the front deletes the cookie and asks for a login. It is also the
	// cause the session of such a check ends with.
	ErrAppSessionEnded = errors.New("app session ended")
	// ErrUnknownApp: a host that names no application of the pool.
	ErrUnknownApp = errors.New("werbot: unknown application")
	// errUnauthenticated: no token, or one the server does not redeem.
	errUnauthenticated = errors.New("werbot: authentication required")
)

// NotReadyError is an ErrNotReady whose text the user reads in the answer.
type NotReadyError string

func (e NotReadyError) Error() string { return "werbot: " + string(e) }

// Is makes it an ErrNotReady.
func (NotReadyError) Is(target error) bool { return target == ErrNotReady }

// Route is the resource a host label names. Bearer: its connector takes
// the app session token as Authorization: Bearer (BearerAppToken), so its
// clients are no browsers: it has no login and no cookie.
type Route struct {
	ResourceID uuid.UUID
	Name       string
	Bearer     bool
}

// Redeem is a login code the browser brings back from Werbot with its state,
// or an access token (AccessToken; Werbot-Token) to open an app session with.
type Redeem struct {
	Code, State, AccessToken string
	ResourceID               uuid.UUID
	ClientIP                 netip.Addr
}

// Control is the Werbot server as the front sees it.
type Control interface {
	// TLS is the apps domain of the pool and its certificate.
	TLS(ctx context.Context) (TLSState, error)
	// RedeemAppCode spends a login code for an app session token, or opens
	// the app session of an access token. Errors wrap ErrNotReady when the
	// server is unreachable.
	RedeemAppCode(ctx context.Context, r Redeem) (token string, expires time.Time, err error)
	// CheckAppSession checks the app session of a token hash; errors wrap
	// ErrNotReady when the server is unreachable or failed itself,
	// ErrAppSessionEnded when the server no longer has the app session; any
	// other error is a refusal.
	CheckAppSession(ctx context.Context, tokenHash [32]byte, ip netip.Addr) error
	// RevokeAppSession revokes the app session of a token hash (logout) and
	// reports whether one was live; none is no error.
	RevokeAppSession(ctx context.Context, tokenHash [32]byte) (revoked bool, err error)
}

// Session is a live gateway http session of one app token.
type Session struct {
	Handler http.Handler // nil when the session started without a handler
	Done    <-chan struct{}
	End     func(cause error)
}

// Sessions opens gateway http sessions; errors wrap ErrAppSessionEnded (no
// live app session of the token), ErrDenied, ErrNotReady, ErrBusy or ErrTooManySessions.
type Sessions interface {
	Open(ctx context.Context, rt Route, token string, ip netip.Addr) (Session, error)
}

// Front is the https entry of one gateway.
type Front struct {
	ctl      Control
	sessions Sessions
	route    func(label string) (Route, error)
	log      *slog.Logger
	now      func() time.Time
	base     context.Context // Serve's context: sessions outlive requests
	stop     context.Context // Serve's stop context: checks outlive the drain too

	cert        atomic.Pointer[certState]
	certTimeout time.Duration // bounds a certificate load
	certMu      sync.Mutex
	certNext    time.Time
	certErr     string // the last load error logged; "": loaded

	liveMu sync.Mutex
	live   map[sessionKey]*entry

	fails failures // refused login attempts per client IP
}

// New is a front whose hosts route through route: it answers ErrUnknownApp
// for a label of no application, ErrNotReady without a policy snapshot.
func New(ctl Control, s Sessions, route func(label string) (Route, error), logger *slog.Logger) *Front {
	return &Front{ctl: ctl, sessions: s, route: route, log: logger, now: time.Now, stop: context.Background(), certTimeout: 5 * time.Second, live: map[sessionKey]*entry{}}
}

// Serve answers https on ln until ctx ends; the first certificate load runs
// before the first connection. When ctx ends new connections are refused at
// once and running requests go on until they end or stop ends (the
// gateway's drain is over): then every connection is closed, also one whose
// client stopped reading.
func (f *Front) Serve(ctx, stop context.Context, ln net.Listener) error {
	f.base, f.stop = ctx, stop
	f.certNext = f.now().Add(CertRefresh)
	f.refreshCert(ctx)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	srv := &http.Server{
		Handler:           f,
		ConnContext:       WithConn,
		Protocols:         &protocols,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: f.getCertificate},
		MaxHeaderBytes:    64 << 10,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          logging.HTTP(f.log, nil), // a session takes its credential out of a panic
	}
	shut := make(chan struct{})
	unwatch := context.AfterFunc(ctx, func() {
		defer close(shut)
		_ = srv.Shutdown(stop) // until the running requests end or stop does
		_ = srv.Close()
	})
	if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
		unwatch()
		_ = srv.Close()
		return err
	}
	<-shut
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
	rt, err := f.routeHost(r.Host, st.domain)
	if err != nil {
		openError(w, err)
		return
	}
	if sub, ok := namespace(r.URL.Path); ok {
		f.serveWerbot(w, r, sub, rt, st)
		return
	}
	f.serveApp(w, r, rt)
}

// serveApp sends the request to the app session of its token; without one,
// or after the server ended its session, a browser goes to the login and
// any other client, and any client of a bearer route, gets 401.
func (f *Front) serveApp(w http.ResponseWriter, r *http.Request, rt Route) {
	tok, ok := tokenOf(r, rt)
	if !ok {
		unauthenticated(w, r, rt)
		return
	}
	s, err := f.session(r.Context(), rt, tok, clientIP(r))
	if errors.Is(err, ErrAppSessionEnded) {
		if !rt.Bearer {
			http.SetCookie(w, werbotCookie(CookieName, "", -1))
		}
		unauthenticated(w, r, rt)
		return
	}
	if err != nil {
		openError(w, err)
		return
	}
	s.Handler.ServeHTTP(w, r)
}

// unauthenticated sends a browser's GET to the login; any other request
// gets 401, and so does every request of a bearer route.
func unauthenticated(w http.ResponseWriter, r *http.Request, rt Route) {
	if !rt.Bearer && r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/.werbot/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	http.Error(w, errUnauthenticated.Error(), http.StatusUnauthorized)
}

// openError answers a failed session open.
func openError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnknownApp):
		http.Error(w, ErrUnknownApp.Error(), http.StatusNotFound)
	case errors.Is(err, errUnauthenticated):
		http.Error(w, errUnauthenticated.Error(), http.StatusUnauthorized)
	case errors.Is(err, ErrDenied):
		http.Error(w, ErrDenied.Error(), http.StatusForbidden)
	case errors.Is(err, ErrBusy):
		http.Error(w, ErrBusy.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, ErrTooManySessions):
		http.Error(w, ErrTooManySessions.Error(), http.StatusForbidden) // kubectl shows the text of no other status
	case errors.Is(err, errTooMany):
		tooMany(w)
	default:
		notReady(w, err)
	}
}

// notReady answers an outage err, with the words of a NotReadyError if it is one.
func notReady(w http.ResponseWriter, err error) {
	text := ErrNotReady.Error()
	if own, ok := errors.AsType[NotReadyError](err); ok {
		text = own.Error()
	}
	http.Error(w, text, http.StatusServiceUnavailable)
}

// clientIP is the peer address: the front is the edge.
func clientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}
