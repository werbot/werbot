package gateway

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
)

// webConn is the gateway connector of type "webapp": it serves http with the
// handler h and keeps Serve running until the session ends.
type webConn struct{ h *webHandler }

func (webConn) Type() string  { return "webapp" }
func (webConn) Kinds() []Kind { return []Kind{KindHTTP} }
func (webConn) Serve(ctx context.Context, _ *Session) error {
	<-ctx.Done()
	return nil
}
func (c webConn) Handler(_ context.Context, _ *Session) (http.Handler, error) {
	if c.h.panics.Load() {
		panic("handler bug")
	}
	return c.h, nil
}

// webHandler answers 200 "pong", or blocks until the request is canceled
// when the path is /hang; Close notes itself in the control's event log.
type webHandler struct {
	mu      sync.Mutex
	onClose func()
	panics  atomic.Bool // Handler panics
	onServe func(*http.Request)
}

func (h *webHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	on := h.onServe
	h.mu.Unlock()
	if on != nil {
		on(r)
	}
	if r.URL.Path == "/hang" {
		<-r.Context().Done()
		return
	}
	if r.URL.Path != "/empty" {
		_, _ = io.WriteString(w, "pong")
	}
}

func (h *webHandler) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.onClose != nil {
		h.onClose()
	}
	return nil
}

// noHandlerConn serves http by name but has no Handler: not an HTTPConnector.
type noHandlerConn struct{}

func (noHandlerConn) Type() string  { return "nohandler" }
func (noHandlerConn) Kinds() []Kind { return []Kind{KindHTTP} }
func (noHandlerConn) Serve(ctx context.Context, _ *Session) error {
	<-ctx.Done()
	return ctx.Err()
}

var theWebHandler = &webHandler{}

func init() {
	for _, n := range []string{"webapp", "nohandler"} {
		connector.Register(connector.Type{Name: n, NewConfig: func() proto.Message { return &emptypb.Empty{} },
			Validate: func(proto.Message) error { return nil }, Actions: []string{n + ".connect"},
			Kinds: []connector.Kind{connector.KindHTTP}, Recorded: []connector.Kind{connector.KindHTTP}, RecordFormat: connector.RecordQuerylog})
	}
	RegisterConnector(webConn{h: theWebHandler})
	RegisterConnector(noHandlerConn{})
}

// appCtl is a control plane that also knows app sessions; it records what
// the pipeline sent.
type appCtl struct {
	*fakeControl
	am      sync.Mutex
	check   func(hash [32]byte, ip netip.Addr) (AppSession, error)
	hashes  [][32]byte
	started []startArgs
	kinds   []Kind
}

func (a *appCtl) CheckAppSession(_ context.Context, hash [32]byte, ip netip.Addr) (AppSession, error) {
	a.am.Lock()
	a.hashes = append(a.hashes, hash)
	check := a.check
	a.am.Unlock()
	return check(hash, ip)
}

func (a *appCtl) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes, paths []string, args startArgs) (started, error) {
	a.am.Lock()
	a.started, a.kinds = append(a.started, args), append(a.kinds, kind)
	a.am.Unlock()
	return a.fakeControl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
}

// httpEnv is a pipeline with the resources "web" (webapp) and "bare"
// (a type whose gateway connector has no Handler), and one app session.
type httpEnv struct {
	*pipeEnv
	ctl     *appCtl
	appID   uuid.UUID
	webID   uuid.UUID
	formats chan string
}

const appToken = "app-token-0123456789abcdef"

func newHTTPEnv(t *testing.T) *httpEnv {
	t.Helper()
	e := &httpEnv{pipeEnv: newPipeEnv(t, 10), appID: uuid.New(), formats: make(chan string, 4)}
	e.m["rweb"], e.m["rbare"] = uuid.New(), uuid.New()
	e.f.setPolicy(compileTest(t, e.m, pipePolicies, nil, res{"rweb", "web", "webapp"}, res{"rbare", "bare", "nohandler"}, res{"rfake", "fake", "fake"}))
	e.webID = e.m["rweb"]
	e.ctl = &appCtl{fakeControl: e.f}
	e.ctl.check = func(_ [32]byte, _ netip.Addr) (AppSession, error) {
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.webID, Expires: time.Now().Add(time.Hour)}, nil
	}
	e.p.ctl = e.ctl
	e.p.cfg.Recording = func(id uuid.UUID, _, _ int, format string) RecordingSink {
		e.formats <- format
		return spySink{f: e.f, p: e.p, id: id}
	}
	return e
}

func (e *httpEnv) req(resource string) OpenRequest {
	return OpenRequest{Front: "https", Kind: KindHTTP, Identity: Identity{Method: "app-session", Value: appToken},
		Resource: resource, ClientIP: netip.MustParseAddr("192.0.2.7")}
}

// run serves s on its connector in the background, the way the https front
// does, and returns the cancel of its context and the Run result.
func (e *httpEnv) run(t *testing.T, s *Session) (context.CancelCauseFunc, <-chan error) {
	t.Helper()
	c, ok := LookupConnector(s.Resource.Type)
	if !ok {
		t.Fatal("no connector")
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	done, finished := make(chan error, 1), make(chan struct{})
	go func() { done <- e.p.Run(ctx, s, c); close(finished) }()
	select {
	case <-s.HTTP.Ready:
	case <-time.After(5 * time.Second):
		t.Fatal("handler not ready")
	}
	// Run spools the session end into the test's temp dir: it must be over
	// before the spool and the dir are cleaned up.
	t.Cleanup(func() { cancel(nil); <-finished })
	return cancel, done
}

func (e *httpEnv) hashOf(token string) [32]byte { return sha256.Sum256([]byte(token)) }

func getPath(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://web.apps.example.test"+path, nil))
	return w
}
