package kubeproxy_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// An output that is cut is no success for kubectl, whatever ended the command and also
// when its client paused, so that the reason does not reach it: the connection is closed
// under it then, which over SPDY ends every stream as a whole one ends.
func TestCutOutputIsNoSuccess(t *testing.T) {
	child := func(why string) func(e *execEnv) {
		return func(e *execEnv) { e.kids.opened()[0].cut(reason(why)) }
	}
	session := func(why string) func(e *execEnv) { return func(e *execEnv) { e.end(reason(why)) } }
	for name, c := range map[string]struct {
		cut  func(e *execEnv) // nil: it ends by itself
		told string           // to a client that reads
	}{
		"terminated":         {child("terminated"), "werbot: session closed: terminated"},
		"idle":               {nil, ""}, // only one that pauses
		"longest time":       {child("max_duration"), "werbot: session closed: max duration"},
		"access lost":        {child("access_revoked"), "werbot: session closed: access revoked"},
		"policy too old":     {child("policy_stale"), "werbot: session closed: policy stale"},
		"recording failed":   {child("recording_unavailable"), "werbot: session closed: recording unavailable"},
		"filter failed":      {child(gateway.EndReasonFilterFailed), "werbot: PII filter failed"},
		"parent ended":       {session("terminated"), "werbot: session closed: terminated"},
		"gateway shuts down": {session("gateway_shutdown"), "werbot: session closed: gateway shutdown"},
		"gateway removed":    {session("gateway_removed"), "werbot: session closed: gateway removed"},
		"cluster broke":      {func(e *execEnv) { e.up.cut() }, "werbot: the stream of the cluster broke"},
	} {
		for _, paused := range []bool{false, true} {
			if !paused && c.cut == nil {
				continue
			}
			t.Run(map[bool]string{false: name, true: name + ", paused"}[paused], func(t *testing.T) {
				for protocol := range protocols {
					t.Run(protocol, func(t *testing.T) {
						kubeproxy.SetEndGrace(t, cutGrace)
						e := newExecEnv(t, (*execEnv).overTLS, flows)
						e.kids.forget = true
						cut := c.cut
						if cut == nil {
							e.kids.idle, cut = 300*time.Millisecond, func(*execEnv) {}
						}
						err := cutOutput(t, e, protocol, cut, paused, name != "cluster broke")
						require.Error(t, err, "a cut output")
						if !paused {
							require.EqualError(t, err, c.told)
						}
						t.Log(err)
					})
				}
			})
		}
	}
}

// cutGrace is how long a connection stays in the tests of a cut.
const cutGrace = 50 * time.Millisecond

// cutOutput is what the client of a command of e reads after cut. One that paused goes on
// when the connection is closed; the gateway waits for it (ends is false) when the cluster
// is gone, for then nobody ended the command.
func cutOutput(t *testing.T, e *execEnv, protocol string, cut func(*execEnv), paused, ends bool) error {
	t.Helper()
	began, gate, done := make(chan struct{}, 1), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- e.at.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: writerFunc(func([]byte) error {
			select {
			case began <- struct{}{}:
			default:
			}
			if paused {
				<-gate
			}
			return nil
		})})
	}()
	<-began
	time.Sleep(100 * time.Millisecond) // the connection fills
	cut(e)
	if paused && ends {
		e.lines(t, 1)
	}
	if paused {
		time.Sleep(3 * cutGrace)
		close(gate)
	}
	err := wait(t, done, 5*time.Second)
	e.half().requireEnded(t, 10*time.Second)
	return err
}

// flows is a command whose output has no end.
func flows(_ context.Context, c *kubetest.Command) error { return fill(c.Stdout) }

// The gateway can go away with its machine, or the network between: nothing but what
// kubectl has tells it that the output is not whole.
func TestLostConnectionIsNoSuccess(t *testing.T) {
	eachWay(t, flows, func(t *testing.T, e *execEnv, protocol string) {
		e.kids.forget = true
		u, err := url.Parse(e.at.url)
		require.NoError(t, err)
		between := newWire(t, u.Host)
		u.Host = between.addr
		began, done := make(chan struct{}, 1), make(chan error, 1)
		go func() {
			done <- target{u.String(), e.at.cfg}.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: writerFunc(func([]byte) error {
				select {
				case began <- struct{}{}:
				default:
				}
				return nil
			})})
		}()
		<-began
		between.cut()
		require.Error(t, wait(t, done, 5*time.Second))
	})
}

// wire is a TCP relay to a server, whose connections a test can cut.
type wire struct {
	upstream
	addr string
}

func newWire(t *testing.T, to string) *wire {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	w := &wire{upstream{dial: new(net.Dialer).DialContext}, ln.Addr().String()}
	var copies sync.WaitGroup
	copies.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := w.connect(context.WithoutCancel(t.Context()), "tcp", to)
			if err != nil {
				_ = c.Close()
				continue
			}
			for _, d := range [][2]net.Conn{{c, s}, {s, c}} {
				copies.Go(func() { _, _ = io.Copy(d[0], d[1]); _ = c.Close(); _ = s.Close() })
			}
		}
	})
	t.Cleanup(func() { _ = ln.Close(); w.cut(); copies.Wait() })
	return w
}

// kubectl goes on to send its input after it closed that stream, which it does as soon as
// the gateway closed its side. The status must reach it all the same.
func TestStatusAfterLateInput(t *testing.T) {
	sent := make(chan struct{})
	h := newHalf(t, func(context.Context, *kubetest.Command) error { <-sent; return &kubeproxy.ExitError{Code: 3} })
	g := h.dial(t)
	c := upgradeSPDY(t, g)
	status, in := openStream(t, c, "error"), openStream(t, c, "stdin")
	openStream(t, c, "stdout")
	require.NoError(t, in.Close())
	for range 3 {
		_, err := in.Write([]byte("late"))
		require.NoError(t, err)
	}
	_, err := c.Ping() // the gateway read all before it
	require.NoError(t, err)
	close(sent)
	got, err := io.ReadAll(status)
	require.NoError(t, err)
	require.JSONEq(t, string(kubeproxy.StatusOf(&kubeproxy.ExitError{Code: 3})), string(got))
	require.False(t, json.Valid(got[:1]), "what comes first is no status")
	require.NoError(t, g.Close())
	h.requireEnded(t, 3*time.Second)
}
