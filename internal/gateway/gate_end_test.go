package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// TestWaitEndReleasesCredential: a session that ends while it waits never
// reaches its connector and releases the credential issued for it, once:
// a refusal or a gate error ends it gate_denied, a cut by its own end.
func TestWaitEndReleasesCredential(t *testing.T) {
	for name, c := range map[string]struct {
		end    func(e *pipeEnv, s *Session, ch chan step)
		text   string
		reason string
	}{
		"refused":    {func(_ *pipeEnv, _ *Session, ch chan step) { ch <- doTerminate("no") }, "no\r\n", endGateDenied},
		"gate error": {func(_ *pipeEnv, _ *Session, ch chan step) { ch <- doFail(errors.New("gone")) }, gateFailedText + "\r\n", endGateDenied},
		"terminated": {func(e *pipeEnv, s *Session, _ chan step) { e.p.active.Terminate(s.ID, "terminated") }, "Session closed: terminated\r\n", "terminated"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ch := steps(doWait(waitLine))
				e, spy := newGateEnv(t, &testGate{on: "fake", admit: scripted(ch)})
				s, client, done := runGated(t, e, "fake")
				readText(t, client, waitLine+"\r\n")
				issued, released := spy.calls()
				require.Equal(t, []int{1, 0}, []int{issued, released}, "issued before the wait")
				c.end(e, s, ch)
				readText(t, client, c.text)
				<-done
				assert.Equal(t, []string{c.reason}, e.endedWith(s.ID))
				_, released = spy.calls()
				assert.Equal(t, 1, released, "released once")
			})
		})
	}
}

// A refusal and the end of the client: the first one counts, also when await
// looks only later. A start after either starts nothing.
func TestAwaitFirstOfRefusalAndEnd(t *testing.T) {
	refuse := func(g *gateRun, _ func()) { g.refuse(&GateError{Text: "no"}) }
	leave := func(_ *gateRun, cancel func()) { cancel() }
	for name, c := range map[string]struct {
		first, then func(*gateRun, func())
		want        error
	}{
		"refused, then left": {refuse, leave, ErrGateDenied},
		"left, then refused": {leave, refuse, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			g := newGateRun(ctx, 1, true)
			g.holdIdle = func() func() { return func() {} }
			c.first(g, cancel)
			c.then(g, cancel)
			g.start(0)
			require.ErrorIs(t, g.await(ctx, &Session{}, nil), c.want)
		})
	}
}

// TestGateMetrics: the waiting gauge counts sessions that wait; every
// refusal counts once by its reason.
func TestGateMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doWait(waitLine))
		g := &testGate{on: "*", admit: scripted(ch)}
		e, _ := newGateEnv(t, g)
		_, client, done := runGated(t, e, "echo")
		readText(t, client, waitLine+"\r\n")
		assert.Contains(t, e.metrics(t), "werbot_gateway_gate_waiting 1\n")
		ch <- doTerminate("no")
		readText(t, client, "no\r\n")
		<-done
		assert.Contains(t, e.metrics(t), "werbot_gateway_gate_waiting 0\n")

		for _, admit := range []func(context.Context, sdkgw.GateControl) error{
			func(ctx context.Context, _ sdkgw.GateControl) error { <-ctx.Done(); return nil },
			func(context.Context, sdkgw.GateControl) error { return errors.New("gone") },
		} {
			g.mu.Lock()
			g.admit = admit
			g.mu.Unlock()
			_, err := e.p.Open(t.Context(), e.req("echo", KindTerminal))
			require.ErrorIs(t, err, ErrGateDenied)
		}
		r := e.req("fake", KindExec)
		r.Command = "scp -t /tmp"
		_, err := e.p.Open(t.Context(), r)
		require.ErrorIs(t, err, ErrRestricted)
		m := e.metrics(t)
		for _, reason := range []string{"denied", "timeout", "error", "restricted"} {
			assert.Contains(t, m, `werbot_gateway_gate_denied_total{reason="`+reason+`"} 1`)
		}
	})
}

// halfConn is a stream that can close its write side.
type halfConn struct {
	net.Conn
	closedWrite bool
}

func (h *halfConn) CloseWrite() error { h.closedWrite = true; return nil }

// TestGatedStreamKeepsCloseWrite: a held stream keeps the CloseWrite of
// the stream it holds, and only that; a pause holds what it read and its
// writes until the resume.
func TestGatedStreamKeepsCloseWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close() //nolint:errcheck // test pipe
		hc := &halfConn{Conn: server}
		g := newGateRun(t.Context(), 1, true)
		g.holdIdle = func() func() { return func() {} }
		s := &Session{Kind: KindStream, Stream: hc}
		g.wrap(t.Context(), s)
		cw, ok := s.Stream.(closeWriter)
		require.True(t, ok, "kept")
		require.NoError(t, cw.CloseWrite())
		assert.True(t, hc.closedWrite)
		_, ok = pausedStream(t.Context(), nopStream{}, &g.pz).(closeWriter)
		assert.False(t, ok, "none to keep")

		g.pause(0, true, "r")
		wrote, read := make(chan struct{}), make(chan struct{})
		go func() { _, _ = s.Stream.Write([]byte("x")); close(wrote) }()
		go func() { _, _ = client.Write([]byte("y")) }()
		go func() { _, _ = io.ReadFull(client, make([]byte, 1)) }()
		go func() { _, _ = s.Stream.Read(make([]byte, 1)); close(read) }()
		synctest.Wait()
		for name, ch := range map[string]chan struct{}{"a write": wrote, "a read": read} {
			select {
			case <-ch:
				t.Fatal(name + " passed the pause")
			default:
			}
		}
		g.pause(0, false, "")
		<-wrote
		<-read
		g.stop()
	})
}

// heldProbe records whether the session was still paused when it was
// written; then it runs next once.
type heldProbe struct {
	g    *gateRun
	held []bool
	next func()
}

func (p *heldProbe) Write(b []byte) (int, error) {
	p.held = append(p.held, p.g.pz.ch.Load() != nil)
	if f := p.next; f != nil {
		p.next = nil
		f()
	}
	return len(b), nil
}

// TestResumeTextBeforeTraffic: the terminal reads the pause texts while the
// traffic is still held, so "Session resumed" comes before what it held; a
// pause meanwhile keeps holding the same traffic until its resume; a
// pause after the end holds nothing.
func TestResumeTextBeforeTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGateRun(t.Context(), 2, true)
		g.holdIdle = func() func() { return func() {} }
		probe := &heldProbe{g: g}
		g.term = probe
		g.pause(0, true, "r")
		held := make(chan struct{})
		go func() { _ = g.pz.hold(t.Context()); close(held) }()
		synctest.Wait()
		probe.next = func() { g.pause(1, true, "again") } // on "Session resumed"
		g.pause(0, false, "")
		synctest.Wait()
		select {
		case <-held:
			t.Fatal("the traffic ran while paused again")
		default:
		}
		g.pause(1, false, "")
		<-held
		assert.Equal(t, []bool{true, true, true, true}, probe.held)
		assert.Nil(t, g.pz.ch.Load(), "the traffic runs")
		g.stop()
		g.pause(0, true, "late")
		assert.Nil(t, g.pz.ch.Load(), "no pause after the end: the close text passes")
	})
}

// TestCommandWithoutGateListener: an event reaches a gate that listens;
// once every Admit returned it fails at once.
func TestCommandWithoutGateListener(t *testing.T) {
	got := make(chan sdkgw.GateEvent, 1)
	listen := func(_ context.Context, ctl sdkgw.GateControl) error {
		ctl.Start()
		for e := range ctl.Events() {
			got <- e
		}
		return nil
	}
	p := admitOnly()
	s := &Session{ID: uuid.New(), Kind: KindTerminal}
	g, err := p.admit(t.Context(), s, nil, gateOf(listen))
	require.NoError(t, err)
	ev := sdkgw.GateEvent{Type: sdkgw.GatePause, UserID: uuid.New(), Login: "mod", Reason: "r"}
	require.NoError(t, g.send(t.Context(), ev), "positive control: a gate listens")
	assert.Equal(t, ev, <-got)
	g.stop()

	g, err = p.admit(t.Context(), s, nil, gateOf(func(_ context.Context, ctl sdkgw.GateControl) error { ctl.Start(); return nil }))
	require.NoError(t, err)
	defer g.stop()
	require.Eventually(t, func() bool { return errors.Is(g.send(t.Context(), ev), errNoGateListener) }, 2*time.Second, time.Millisecond,
		"no gate listens: an error at once")
}
