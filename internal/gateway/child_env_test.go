package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// sessionConn is webapp that hands the test the session it serves.
type sessionConn struct {
	webConn
	got chan *Session
}

func (c sessionConn) Handler(_ context.Context, s *Session) (http.Handler, error) {
	c.got <- s
	return c.h, nil
}

func (c sessionConn) session() *Session { return <-c.got }

// childStart is what the control plane got for a child.
type childStart struct {
	kind            Kind
	target, command string
	args            startArgs
}

// childCtl answers a child as the server does: no credential.
type childCtl struct {
	*appCtl
	cm       sync.Mutex
	children []childStart
	err      error    // of a child's start
	required []string // the modules a child requires
}

func (c *childCtl) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes, paths []string, args startArgs) (started, error) {
	if args.ParentID == uuid.Nil {
		return c.appCtl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
	}
	c.cm.Lock()
	defer c.cm.Unlock()
	c.children = append(c.children, childStart{kind, target, command, args})
	if c.err != nil {
		return started{}, c.err
	}
	st, err := c.appCtl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
	st.Secret, st.Required = Secret{}, c.required
	return st, err
}

func (c *childCtl) childStarts() []childStart {
	c.cm.Lock()
	defer c.cm.Unlock()
	return slices.Clone(c.children)
}

// castSink keeps the events of an asciicast; spySink notes whether it closed
// after its session end was spooled.
type castSink struct {
	spySink
	format string
	log    *eventLog // of the environment: the recordings in the order they closed
	mu     sync.Mutex
	events []string
}

func (s *castSink) add(ev string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
}
func (s *castSink) Output(p []byte)       { s.add("o:" + string(p)) }
func (s *castSink) Input(p []byte)        { s.add("i:" + string(p)) }
func (s *castSink) Resize(cols, rows int) { s.add(fmt.Sprintf("r:%dx%d", cols, rows)) }
func (s *castSink) Close(ctx context.Context) error {
	s.log.add(s.id.String())
	return s.spySink.Close(ctx)
}
func (s *castSink) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// childEnv is a running http session, the parent of the test's children.
type childEnv struct {
	*httpEnv
	ctl    *childCtl
	parent *Session
	end    context.CancelCauseFunc // of the parent
	done   <-chan error            // its Run
	casts  sync.Map                // session id → *castSink
	closed eventLog                // the recordings in the order they closed
}

func newChildEnv(t *testing.T) *childEnv {
	t.Helper()
	return serveParent(t, newHTTPEnv(t), sessionConn{webConn{h: theWebHandler}, make(chan *Session, 1)})
}

// serveParent runs the parent, a session on the resource "web" of env, on conn.
func serveParent(t *testing.T, env *httpEnv, conn interface {
	Connector
	session() *Session
}) *childEnv {
	t.Helper()
	e := &childEnv{httpEnv: env}
	e.ctl = &childCtl{appCtl: e.httpEnv.ctl}
	e.p.ctl = e.ctl
	e.p.cfg.Recording = func(id uuid.UUID, _, _ int, format string) RecordingSink {
		s := &castSink{spySink: spySink{f: e.f, p: e.p, id: id}, format: format, log: &e.closed}
		e.casts.Store(id, s)
		return s
	}
	swapConnector(t, conn)
	r := e.req("web")
	r.Transport = "ws"
	s, err := e.p.Open(t.Context(), r)
	require.NoError(t, err)
	e.end, e.done = e.run(t, s)
	e.parent = conn.session()
	return e
}

// cast is the recording of session id.
func (e *childEnv) cast(id uuid.UUID) *castSink {
	v, _ := e.casts.Load(id)
	s, _ := v.(*castSink)
	return s
}

// child opens an exec of the parent whose output goes to out.
func (e *childEnv) child(t *testing.T, out *syncBuffer) (context.Context, *Session, func(error)) {
	t.Helper()
	ctx, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Target: "a/b/c", Command: "id", Stdin: strings.NewReader("in"), Stdout: out, Stderr: out})
	require.NoError(t, err)
	t.Cleanup(func() { end(nil) }) // before the parent's cleanup
	return ctx, s, end
}

// setPolicies replaces the policies of the snapshot; the resource "web" is there.
func (e *childEnv) setPolicies(t *testing.T, policies string) {
	t.Helper()
	e.f.setPolicy(compileTest(t, e.m, policies, nil, res{"rweb", "web", "webapp"}))
}
