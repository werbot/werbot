package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// admitOnly is a pipeline for admit alone.
func admitOnly() *Pipeline {
	log := slog.New(slog.DiscardHandler)
	return &Pipeline{log: log, active: newActiveSessions(metrics.NewRegistry().Gauge("g", "g"), log)}
}

func gateOf(admit func(context.Context, sdkgw.GateControl) error) []Gate {
	return []Gate{(&testGate{on: "*", admit: admit}).gate()}
}

// waitThen waits with m until the session ends.
func waitThen(m string) func(context.Context, sdkgw.GateControl) error {
	return func(ctx context.Context, ctl sdkgw.GateControl) error { ctl.Wait(m); <-ctx.Done(); return nil }
}

// TestGateWaitNotWaitable: a terminal and a stream its connector accepted
// early and can tell may wait; any other stream is refused with the text.
func TestGateWaitNotWaitable(t *testing.T) {
	p := admitOnly()
	for _, c := range []struct {
		s *Session
		c Connector
	}{{&Session{Kind: KindTerminal}, fakeConn{}}, {&Session{Kind: KindStream, Stream: nopStream{}}, waitConn{}}} {
		g, err := p.admit(t.Context(), c.s, c.c, gateOf(waitThen("m")))
		require.NoError(t, err, "positive control: %s", c.c.Type())
		assert.False(t, g.started, "waiting")
		g.stop()
	}
	for _, c := range []struct {
		s *Session
		c Connector
	}{{&Session{Kind: KindStream, Stream: nopStream{}}, funcConn{typ: "querylogger"}}, {&Session{Kind: KindStream}, waitConn{}}} {
		_, err := p.admit(t.Context(), c.s, c.c, gateOf(waitThen("m")))
		assert.Equal(t, &GateError{Text: "m"}, err, c.c.Type())
	}
}

// nopStream is a stream that was accepted.
type nopStream struct{ io.ReadWriteCloser }

// TestGateDecisionTimeout: a gate that does not decide in
// GateDecisionTimeout refuses the session then, and its Admit ends.
func TestGateDecisionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ended := make(chan struct{})
		silent := func(ctx context.Context, _ sdkgw.GateControl) error { <-ctx.Done(); close(ended); return nil }
		start := time.Now()
		_, err := admitOnly().admit(t.Context(), &Session{Kind: KindTerminal}, nil, gateOf(silent))
		assert.Equal(t, &GateError{Text: "session gate timed out"}, err)
		assert.Equal(t, GateDecisionTimeout, time.Since(start))
		<-ended
	})
}

// TestGateErrorFailsClosed: an error of Admit before the start refuses the
// session and is logged; a client that leaves ends the decision.
func TestGateErrorFailsClosed(t *testing.T) {
	var logs syncBuffer
	p := admitOnly()
	p.log = slog.New(slog.NewTextHandler(&logs, nil))
	fail := func(context.Context, sdkgw.GateControl) error { return errors.New("server unreachable") }
	_, err := p.admit(t.Context(), &Session{Kind: KindTerminal}, nil, gateOf(fail))
	assert.Equal(t, &GateError{Text: "session gate failed"}, err)
	assert.Contains(t, logs.String(), "server unreachable")

	ctx, cancel := context.WithCancelCause(t.Context())
	left := errors.New("client left")
	cancel(left)
	_, err = p.admit(ctx, &Session{Kind: KindTerminal}, nil, gateOf(waitThen("m")))
	assert.ErrorIs(t, err, left, "the client left: no gate refusal")
}

// TestGateReturnWithoutStart: Admit returning without a start, also after
// a wait, refuses the session.
func TestGateReturnWithoutStart(t *testing.T) {
	p := admitOnly()
	failed := &GateError{Text: "session gate failed"}
	_, err := p.admit(t.Context(), &Session{Kind: KindTerminal}, nil, gateOf(func(context.Context, sdkgw.GateControl) error { return nil }))
	assert.Equal(t, failed, err, "no decision")

	// after a wait the first decision may come before the return: the
	// refusal is then the session's, for the wait to end with
	g, err := p.admit(t.Context(), &Session{Kind: KindTerminal}, nil, gateOf(func(_ context.Context, ctl sdkgw.GateControl) error {
		ctl.Wait("m")
		return nil
	}))
	if err == nil {
		defer g.stop()
		require.Eventually(t, func() bool { return g.refusal() != nil }, 2*time.Second, time.Millisecond)
		err = g.refusal()
	}
	assert.Equal(t, failed, err, "a wait, then a return")
}
