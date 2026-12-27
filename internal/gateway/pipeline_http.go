package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/internal/connector/site"
)

const errNotReady = "werbot: gateway is not ready, try again later"

// AnswerMark with the value GatewayMark is on every answer the gateway's
// handler of an http session writes itself; those net/http writes before the
// handler (400, 417, 431, "OPTIONS *") have none. The gateway takes that header
// off the application's answers, which could have the same texts; http_request
// (internal/mcpserver) reads it.
const AnswerMark = "Werbot-Answer"

// GatewayMark is the value of AnswerMark.
const GatewayMark = "gateway"

// errNoHandler ends a session whose connector gave no handler.
var errNoHandler = errors.New("gateway: the connector gave no http handler")

// inflightWait bounds the wait for requests to end after their session did.
const inflightWait = 5 * time.Second

// openApp opens a KindHTTP session. The app session token of the identity
// is checked on the server (fail-closed: no snapshot, no app control plane or
// an unreachable server is ErrNotReady, an unknown token or another
// resource's session ErrDenied); then the usual Open runs for its user.
func (p *Pipeline) openApp(ctx context.Context, r OpenRequest) (*Session, error) {
	app, err := p.appSession(ctx, r)
	if err != nil {
		p.deny(ctx, r, AccessRequest{}, err)
		return nil, p.reject(err)
	}
	r.app, r.Handshake = &app, &Handshake{User: app.User, At: p.now()}
	s, err := p.Open(ctx, r)
	if err != nil {
		return nil, err
	}
	s.HTTP = &HTTPSession{Ready: make(chan struct{})}
	return s, nil
}

// appSession checks the token of r for the resource it asks for.
func (p *Pipeline) appSession(ctx context.Context, r OpenRequest) (AppSession, error) {
	pol := p.ctl.Policy()
	if pol == nil || !p.ctl.Connected() {
		return AppSession{}, ErrNotReady
	}
	res, ok := pol.Resource(r.Resource)
	if !ok || r.Identity.Method != "app-session" {
		return AppSession{}, ErrDenied
	}
	c, ok := LookupConnector(res.Type)
	if !ok {
		return AppSession{}, ErrUnsupportedType
	}
	if _, ok := c.(HTTPConnector); !ok {
		return AppSession{}, ErrUnsupportedKind
	}
	app, err := p.ctl.CheckAppSession(ctx, sha256.Sum256([]byte(r.Identity.Value)), r.ClientIP)
	if err != nil {
		return AppSession{}, appCheckErr(err)
	}
	if app.ResourceID != res.ID {
		return AppSession{}, ErrDenied
	}
	return app, nil
}

// appCheckErr is controlErr of a refused CheckAppSession; NotFound (no live
// app session of the token) also wraps ErrNoAppSession.
func appCheckErr(err error) error {
	if connect.CodeOf(err) == connect.CodeNotFound {
		return fmt.Errorf("%w: %w: %w", ErrDenied, ErrNoAppSession, err)
	}
	return controlErr(err)
}

// withHTTP is c for a session served under ctx: for KindHTTP the connector that makes the
// handler of the session, hands it to the front and closes it before Serve
// returns; any other session keeps c.
func (p *Pipeline) withHTTP(ctx context.Context, s *Session, c Connector) Connector {
	hc, ok := c.(HTTPConnector)
	if s.HTTP == nil || !ok {
		return c
	}
	return &httpServing{Connector: c, hc: hc, m: meter{ctx, p.active.countersOf(s.ID), p.meters}, idle: make(chan struct{})}
}

// httpServing serves an http session: Handler, then Serve of the connector
// while the front uses the handler.
type httpServing struct {
	Connector
	hc      HTTPConnector
	m       meter
	mu      sync.Mutex
	running int           // requests being served
	closed  bool          // no request starts
	idle    chan struct{} // closed when closed and running is 0
}

func (h *httpServing) Serve(ctx context.Context, s *Session) error {
	hd, err := h.hc.Handler(ctx, s)
	if err == nil && hd == nil {
		err = errNoHandler
	}
	if err == nil {
		s.HTTP.Handler = h.wrap(ctx, s.redactPanics(hd))
		defer h.closeHandler(hd)
	}
	s.HTTP.markReady()
	if err != nil {
		return err
	}
	return h.Connector.Serve(ctx, s)
}

// closeHandler stops new requests, waits for the ones still running (their
// context is canceled with the session) and closes the handler, so its log
// is complete before the session end.
func (h *httpServing) closeHandler(hd http.Handler) {
	h.mu.Lock()
	h.closed = true
	if h.running == 0 {
		close(h.idle)
	}
	h.mu.Unlock()
	select {
	case <-h.idle:
	case <-time.After(inflightWait):
	}
	if c, ok := hd.(io.Closer); ok {
		_ = c.Close()
	}
}

// enter admits a request; false once the handler is closing.
func (h *httpServing) enter() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.running++
	return true
}

func (h *httpServing) leave() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running--; h.running == 0 && h.closed {
		close(h.idle)
	}
}

// wrap is hd with every request bound to the session: its context ends with
// the session's, its bytes count in the session's counters and each request
// is activity for the idle timeout.
func (h *httpServing) wrap(sctx context.Context, hd http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.enter() {
			w.Header().Set(AnswerMark, GatewayMark)
			http.Error(w, errNotReady, http.StatusServiceUnavailable)
			return
		}
		defer h.leave()
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		defer context.AfterFunc(sctx, func() { cancel(context.Cause(sctx)) })()
		mw := &meteredWriter{ResponseWriter: w, m: h.m, alone: r.ProtoMajor == 1}
		body := &meteredBody{ReadCloser: r.Body, m: h.m}
		body.over.Store(r.Body == nil || r.Body == http.NoBody)
		defer mw.bound(ctx, body)()
		h.m.touch()
		r = r.WithContext(WithActivity(ctx, h.m.touch))
		if r.Body != nil {
			r.Body = body
		}
		hd.ServeHTTP(mw, r)
	})
}

// redactPanics is hd whose panic goes on without the credential of s: the server that
// logs it serves many sessions.
func (s *Session) redactPanics(hd http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if err, _ := v.(error); !errors.Is(err, http.ErrAbortHandler) {
				v = s.redact(fmt.Sprint(v))
			}
			panic(v)
		}()
		hd.ServeHTTP(w, r)
	})
}

type activityKey struct{}

// WithActivity is ctx carrying touch, the mark of activity of its session;
// the handler of an http session sets it on every request.
func WithActivity(ctx context.Context, touch func()) context.Context {
	return context.WithValue(ctx, activityKey{}, touch)
}

// Touch marks the session of the request context active, restarting its
// idle timeout: the frames of an upgraded connection call it, since the
// request itself is long over. It does nothing without a session behind ctx.
func Touch(ctx context.Context) {
	if touch, _ := ctx.Value(activityKey{}).(func()); touch != nil {
		touch()
	}
}

// assertionHook is the hook of a site session: a new assertion from the server.
func (p *Pipeline) assertionHook(s *Session) func(ctx context.Context) (Secret, error) {
	if s.Resource.Type != site.TypeName {
		return nil
	}
	return func(ctx context.Context) (Secret, error) { return p.ctl.RefreshCredential(ctx, s.ID) }
}
