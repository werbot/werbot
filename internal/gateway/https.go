package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// Errors of the apps certificate load the operator acts on.
var (
	errAppsUnsupported = errors.New("apps: the server does not serve the apps certificate, upgrade the server first")
	errAppsOff         = errors.New("apps: the pool has no apps domain")
)

// errFrontHeld is the front's ErrNotReady of a gateway whose server is held.
const errFrontHeld = httpsfront.NotReadyError(HeldText)

// httpsApps is the gateway side of the https front: its control plane over
// the tunnel, its sessions on the pipeline and its routes from the snapshot.
type httpsApps struct {
	tc *tunnelClient
	p  *Pipeline
}

// listenHTTPS opens the https front listener of cfg, or none (nil) when
// cfg.HTTPSAddr is empty.
func listenHTTPS(cfg Config) (net.Listener, error) {
	if cfg.HTTPSAddr == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", cfg.HTTPSAddr)
	if err != nil {
		return nil, fmt.Errorf("gateway https listen: %w", err)
	}
	return ln, nil
}

// serveHTTPS serves the https front on ln (nil: off, nothing runs) until
// ctx ends; a listener that fails starts the drain, like the other fronts.
// The channel gives the front's error once it stopped.
func serveHTTPS(ctx context.Context, ln net.Listener, tc *tunnelClient, p *Pipeline, logger *slog.Logger) <-chan error {
	done := make(chan error, 1)
	if ln == nil {
		done <- nil
		return done
	}
	a := httpsApps{tc: tc, p: p}
	f := httpsfront.New(a, a, a.route, logger)
	go func() {
		err := f.Serve(ctx, p.stop, ln) // its connections close when the drain is over
		if err != nil {
			p.active.startDrain()
		}
		done <- err
	}()
	return done
}

// TLS is the apps certificate of the pool. A server without it (older than
// the gateway, or a pool without an apps domain) leaves the front without
// a certificate.
func (a httpsApps) TLS(ctx context.Context) (httpsfront.TLSState, error) {
	cert, domain, webURL, err := a.tc.GetGatewayTLSCert(ctx)
	switch {
	case err == nil:
		return httpsfront.TLSState{Domain: domain, WebURL: webURL, Cert: cert}, nil
	case connect.CodeOf(err) == connect.CodeUnimplemented:
		return httpsfront.TLSState{}, errAppsUnsupported
	case connect.CodeOf(err) == connect.CodeFailedPrecondition:
		return httpsfront.TLSState{}, errAppsOff
	}
	return httpsfront.TLSState{}, err
}

// RedeemAppCode spends a login code, or opens the app session of an access
// token, which is then its own app session token.
func (a httpsApps) RedeemAppCode(ctx context.Context, r httpsfront.Redeem) (string, time.Time, error) {
	if r.AccessToken != "" {
		_, exp, err := a.tc.RedeemAccessToken(ctx, r.ResourceID, r.AccessToken, r.ClientIP)
		return r.AccessToken, exp, callErr(err)
	}
	_, token, exp, err := a.tc.RedeemAppCode(ctx, r.ResourceID, r.Code, r.State, r.ClientIP)
	return token, exp, callErr(err)
}

// CheckAppSession checks a live session's app session on the server again. A
// server that failed itself (Internal, as without its database, or Canceled)
// or whose answer was cut off has not refused the session: the front keeps it
// as while the server is unreachable, no longer than CheckTTL.
func (a httpsApps) CheckAppSession(ctx context.Context, tokenHash [32]byte, ip netip.Addr) error {
	_, err := a.p.ctl.CheckAppSession(ctx, tokenHash, ip)
	if err == nil {
		return nil
	}
	switch code := connect.CodeOf(err); {
	case code == connect.CodeInternal, code == connect.CodeCanceled,
		code == connect.CodeUnknown && errors.Is(err, io.ErrUnexpectedEOF):
		return httpsfront.ErrNotReady
	}
	return callErr(appCheckErr(err))
}

// RevokeAppSession revokes the app session of a token hash on the server
// (logout of the front).
func (a httpsApps) RevokeAppSession(ctx context.Context, tokenHash [32]byte) (bool, error) {
	revoked, err := a.tc.RevokeAppSession(ctx, tokenHash)
	return revoked, callErr(err)
}

// Open opens the KindHTTP session of token on rt and runs it until it ends
// (End, the drain); its handler is set once it started.
func (a httpsApps) Open(ctx context.Context, rt httpsfront.Route, token string, ip netip.Addr) (httpsfront.Session, error) {
	s, err := a.p.Open(ctx, OpenRequest{Front: httpsfront.Name, Kind: KindHTTP, Identity: Identity{Method: "app-session", Value: token},
		Resource: rt.Name, ClientIP: ip})
	if err != nil {
		return httpsfront.Session{}, openErr(err)
	}
	c, _ := LookupConnector(s.Resource.Type) // Open found it; registrations are never removed
	sctx, cancel := context.WithCancelCause(a.p.stop)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel(nil)
		_ = a.p.Run(sctx, s, c)
	}()
	<-s.HTTP.Ready
	return httpsfront.Session{Handler: s.HTTP.Handler, Done: done, End: func(cause error) { cancel(appEndCause(cause)) }}, nil
}

// route is the application of a host label in the snapshot; without a
// snapshot the gateway is not ready.
func (a httpsApps) route(label string) (httpsfront.Route, error) {
	pol := a.p.ctl.Policy()
	if pol == nil {
		return httpsfront.Route{}, openErr(a.p.whyNotReady(ErrNotReady))
	}
	r, ok := pol.AppRoute(label)
	if !ok {
		return httpsfront.Route{}, httpsfront.ErrUnknownApp
	}
	c, _ := LookupConnector(r.Type) // AppRoute found it
	b, _ := c.(httpsfront.BearerAppToken)
	return httpsfront.Route{ResourceID: r.ID, Name: r.Name, Bearer: b != nil && b.AcceptsBearerAppToken()}, nil
}

// openErr is the front's refusal for an Open error.
func openErr(err error) error {
	switch {
	case errors.Is(err, ErrBusy), errors.Is(err, ErrSpoolMax):
		return httpsfront.ErrBusy
	case errors.Is(err, ErrTooManySessions):
		return httpsfront.ErrTooManySessions
	case isHeld(err):
		return errFrontHeld
	case errors.Is(err, ErrNotReady):
		return httpsfront.ErrNotReady
	case errors.Is(err, ErrNoAppSession):
		return httpsfront.ErrAppSessionEnded
	}
	return httpsfront.ErrDenied
}

// callErr is the front's error for a tunnel call: an unreachable server is
// ErrNotReady, no live app session ErrAppSessionEnded, any other error a
// refusal.
func callErr(err error) error {
	switch {
	case err == nil:
		return nil
	case isHeld(err):
		return errFrontHeld
	case unreachable(err):
		return httpsfront.ErrNotReady
	case errors.Is(err, ErrNoAppSession):
		return httpsfront.ErrAppSessionEnded
	}
	return httpsfront.ErrDenied
}

// appEndCause is the session cause of a front's End cause: logout and an
// app session the server ended keep their end reasons.
func appEndCause(cause error) error {
	switch {
	case errors.Is(cause, httpsfront.ErrLogout):
		return ErrLogout
	case errors.Is(cause, httpsfront.ErrAppSessionEnded):
		return ErrAppSessionEnded
	}
	return nil
}
