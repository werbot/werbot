package gateway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

func init() {
	// prequery is a database type whose streams record queries; its gateway
	// connector (waitConn) is served only while a test needs it (withWaitConn)
	connector.Register(connector.Type{Name: "prequery", Category: connector.CategoryDatabases, NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"prequery.connect"}, Kinds: []connector.Kind{connector.KindStream},
		Recorded: []connector.Kind{connector.KindStream}, RecordFormat: connector.RecordQuerylog,
		Endpoint: func(proto.Message) connector.Endpoint { return connector.Endpoint{AnyTarget: true, NoHealth: true} }})
}

// waitConn is "prequery": preconn's PreSession with GateNotifier; it
// records what it told the clients of its streams, by session.
type waitConn struct{ preConn }

func (waitConn) Type() string { return "prequery" }

var waitTold sync.Map // session id → *[]string

func (waitConn) GateWait(_ context.Context, s *Session, msg string) error {
	tell(s.ID, "wait:"+msg)
	return nil
}
func (waitConn) GateRefuse(_ context.Context, s *Session, msg string) error {
	tell(s.ID, "refuse:"+msg)
	return nil
}

// withWaitConn serves prequery with waitConn until the test ends.
func withWaitConn(t *testing.T) {
	t.Helper()
	RegisterConnector(waitConn{preConn{funcConn{typ: "prequery", kinds: []Kind{KindStream}, serve: block}}})
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		delete(connRegs, "prequery")
	})
}

func tell(id uuid.UUID, what string) {
	v, _ := waitTold.LoadOrStore(id, &[]string{})
	l := v.(*[]string)
	*l = append(*l, what)
}

func toldTo(id uuid.UUID) []string {
	if v, ok := waitTold.Load(id); ok {
		return *v.(*[]string)
	}
	return nil
}

// testGate applies to the resource named on ("*": every one) and decides
// with admit; it records the sessions it saw.
type testGate struct {
	on    string
	admit func(ctx context.Context, ctl sdkgw.GateControl) error

	mu                sync.Mutex
	applied, admitted []sdkgw.Session
	returned          int
}

func (g *testGate) gate() Gate {
	return Gate{Feature: "moderated_sessions",
		Applies: func(s sdkgw.Session) bool {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.applied = append(g.applied, s)
			return g.on == "*" || s.Resource.Name == g.on
		},
		Admit: func(ctx context.Context, s sdkgw.Session, ctl sdkgw.GateControl) error {
			g.mu.Lock()
			g.admitted = append(g.admitted, s)
			admit := g.admit
			g.mu.Unlock()
			defer func() { g.mu.Lock(); g.returned++; g.mu.Unlock() }()
			return admit(ctx, ctl)
		}}
}

func (g *testGate) seen() (applied, admitted []sdkgw.Session, returned int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.applied, g.admitted, g.returned
}

// startFollow starts the session and follows its events to the end.
func startFollow(_ context.Context, ctl sdkgw.GateControl) error {
	ctl.Start()
	for range ctl.Events() {
	}
	return nil
}

// refuseGate refuses the session with refuseText.
func refuseGate(_ context.Context, ctl sdkgw.GateControl) error {
	ctl.Terminate(refuseText)
	return nil
}

// newGateEnv is a pipeEnv whose sessions g gates and the returned issuer
// spy (on fake) serves, with the resources querylog (querylogger) and pre
// (prequery).
func newGateEnv(t *testing.T, g *testGate) (*pipeEnv, *testIssuer) {
	t.Helper()
	spy := dynIssuer("dynamic_db_users", "fake")
	e := issuing(t, spy)
	e.m["rq"], e.m["rpre"], e.m["recho"] = uuid.New(), uuid.New(), uuid.New()
	e.f.setPolicy(compileTest(t, e.m, pipePolicies, nil, res{"rfake", "fake", "fake"}, res{"rblocker", "blocker", "blocker"},
		res{"rstream", "streamonly", "streamonly"}, res{"rdenied", "denied", "fake"}, res{"rq", "querylog", "querylogger"},
		res{"rpre", "pre", "prequery"}, res{"recho", "echo", "echo"}))
	e.p.cfg.Runtime.AddGate(g.gate())
	return e, spy
}

const refuseText = "moderation required: retry when a moderator joins https://werbot.test/ee/moderation/1"

// TestNoGateNoCalls: without a gate that applies nothing is restricted,
// admitted or allocated.
func TestNoGateNoCalls(t *testing.T) {
	e := newPipeEnv(t, 10)
	s := e.open(t, "fake", KindTerminal)
	assert.Equal(t, Restrictions{}, s.Restrictions)
	assert.Nil(t, s.gate)
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = e.p.gates(s) }), "no Runtime")
	e.p.abort(s)

	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = e.p.gates(s) }), "no gate added")
	g := &testGate{on: "other", admit: startFollow}
	e.p.cfg.Runtime.AddGate(g.gate())
	s = e.open(t, "fake", KindTerminal)
	applied, admitted, _ := g.seen()
	assert.Len(t, applied, 1, "asked")
	assert.Empty(t, admitted, "never admitted")
	assert.Equal(t, Restrictions{}, s.Restrictions)
	assert.Nil(t, s.gate)
	e.p.abort(s)
}

// TestGateSessionHasNoSecret: Applies and Admit see the session without
// its secret; Applies before the start (no id), Admit after.
func TestGateSessionHasNoSecret(t *testing.T) {
	g := &testGate{on: "fake", admit: startFollow}
	e, _ := newGateEnv(t, g)
	s := e.open(t, "fake", KindTerminal)
	defer e.p.abort(s)
	require.NotEmpty(t, s.Secret.Value, "positive control: the session has a secret")
	applied, admitted, _ := g.seen()
	require.Len(t, applied, 1)
	require.Len(t, admitted, 1)
	assert.Equal(t, sdkgw.Secret{}, applied[0].Secret)
	assert.Equal(t, sdkgw.Secret{}, admitted[0].Secret)
	assert.Equal(t, uuid.Nil, applied[0].ID)
	assert.Equal(t, s.ID, admitted[0].ID)
	assert.Equal(t, sdkgw.KindTerminal, admitted[0].Kind)
}

// TestGateStartImmediately: a gate that starts lets the session through
// restricted; its Admit ends with the session.
func TestGateStartImmediately(t *testing.T) {
	g := &testGate{on: "fake", admit: startFollow}
	e, spy := newGateEnv(t, g)
	s := e.open(t, "fake", KindTerminal)
	assert.Equal(t, RestrictAll, s.Restrictions)
	require.NotNil(t, s.gate)
	assert.True(t, s.gate.started)
	assert.Equal(t, issuedMarker, string(s.Secret.Value), "the issuer ran after the gate")
	issued, _ := spy.calls()
	assert.Equal(t, 1, issued)
	e.p.abort(s)
	require.Eventually(t, func() bool { _, _, n := g.seen(); return n == 1 }, 2*time.Second, time.Millisecond, "Admit returned")
}

// TestGateRefuseBeforeStart: a gate's Terminate before the start refuses
// the session with its text on every front, ends it gate_denied, issues no
// credential and reports no denial; a stream accepted early is told.
func TestGateRefuseBeforeStart(t *testing.T) {
	t.Run("pipeline", func(t *testing.T) {
		g := &testGate{on: "fake", admit: startFollow}
		e, spy := newGateEnv(t, g)
		s := e.open(t, "fake", KindTerminal)
		e.p.abort(s)
		issued, _ := spy.calls()
		require.Equal(t, 1, issued, "positive control: started, issued")

		g.mu.Lock()
		g.admit = refuseGate
		g.mu.Unlock()
		_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.ErrorIs(t, err, ErrGateDenied)
		assert.Equal(t, refuseText, openText(err, "fake", KindTerminal, nil))
		assert.Equal(t, "denied", streamCloseReason(err))
		issued, _ = spy.calls()
		assert.Equal(t, 1, issued, "no credential issued")
		_, admitted, _ := g.seen()
		assert.Eventually(t, func() bool { return slices.Equal([]string{endGateDenied}, e.f.endsOf(admitted[1].ID)) },
			5*time.Second, time.Millisecond, "ended gate_denied")
		requireDenials(t, e.p)
		assert.Zero(t, e.p.active.used(), "the slot is free")

		withWaitConn(t)
		r := e.req("pre", KindStream)
		r.Target = "10.0.0.1:5432"
		client, server := net.Pipe()
		defer client.Close()                                    //nolint:errcheck // test pipe
		go func() { _, _ = client.Write([]byte("startup!")) }() // the 8 bytes preconn peeks
		r.Accept = func() (io.ReadWriteCloser, error) { return server, nil }
		g.mu.Lock()
		g.on = "pre"
		g.mu.Unlock()
		_, err = e.p.Open(t.Context(), r)
		require.ErrorIs(t, err, ErrGateDenied)
		_, admitted, _ = g.seen()
		assert.Equal(t, []string{"refuse:" + refuseText}, toldTo(admitted[2].ID))
	})

	t.Run("ssh", func(t *testing.T) {
		e := newGatedSSHEnv(t, &testGate{on: "*", admit: refuseGate})
		out, code := sshExec(t, e.client(t, "alice+db"), "ls")
		assert.Equal(t, []any{refuseText + "\r\n", 1}, []any{out, code})
		_, err := e.client(t, "alice+q").Dial("tcp", "10.0.0.1:5432")
		var oce *gossh.OpenChannelError
		require.ErrorAs(t, err, &oce)
		assert.Equal(t, []any{gossh.Prohibited, refuseText}, []any{oce.Reason, oce.Message})
	})

	t.Run("web", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, _ := newGateEnv(t, &testGate{on: "fake", admit: refuseGate})
			w := serveWeb(t, e)
			st := w.open(t, terminalTicket("fake"))
			assert.Equal(t, "denied", st.closedWith(t))
			assert.Equal(t, refuseText+"\r\n", st.output())
		})
	})
}

// TestGatePanicFailsClosed: a panic of Admit before the start refuses its
// session as an error; an ungated session opens next to it.
func TestGatePanicFailsClosed(t *testing.T) {
	g := &testGate{on: "fake", admit: func(context.Context, sdkgw.GateControl) error { panic("gate bug") }}
	e, _ := newGateEnv(t, g)
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	assert.Equal(t, &GateError{Text: "session gate failed"}, err)
	s := e.open(t, "blocker", KindTerminal)
	assert.Nil(t, s.gate)
	e.p.abort(s)
}

// TestGateAppliesPanicGoverns: a gate whose Applies panics governs the
// session: it is restricted and its Admit decides, also to refuse it.
func TestGateAppliesPanicGoverns(t *testing.T) {
	e, _ := newGateEnv(t, &testGate{on: "none", admit: startFollow})
	admit := startFollow
	e.p.cfg.Runtime.AddGate(Gate{Feature: "moderated_sessions", Applies: func(sdkgw.Session) bool { panic("applies bug") },
		Admit: func(ctx context.Context, _ sdkgw.Session, ctl sdkgw.GateControl) error { return admit(ctx, ctl) }})
	s := e.open(t, "fake", KindTerminal)
	assert.Equal(t, RestrictAll, s.Restrictions)
	require.NotNil(t, s.gate, "admitted through the gate")
	e.p.abort(s)

	r := e.req("fake", KindExec)
	r.Command = "scp -t /tmp"
	_, err := e.p.Open(t.Context(), r)
	require.ErrorIs(t, err, ErrRestricted)

	admit = refuseGate
	_, err = e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrGateDenied, "its Admit refuses")
}
