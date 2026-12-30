package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// flow counts what passes through a pod that writes and reads without an end.
type flow struct{ fromPod, toPod atomic.Int64 }

func (f *flow) run(ctx context.Context, c *kubetest.Command) error {
	if c.Stdin != nil {
		go io.Copy(countTo(&f.toPod), c.Stdin) //nolint:errcheck // ends with the connection
	}
	for ctx.Err() == nil {
		if _, err := io.WriteString(c.Stdout, "x"); err != nil {
			return err
		}
		time.Sleep(time.Millisecond)
	}
	return ctx.Err()
}

func countTo(n *atomic.Int64) io.Writer {
	return writerFunc(func(p []byte) error { n.Add(int64(len(p))); return nil })
}

// ticks is an input that gives a byte a millisecond.
type ticks struct{}

func (ticks) Read(p []byte) (int, error) {
	time.Sleep(time.Millisecond)
	return copy(p, "i"), nil
}

// An end of the child session, or of the one it belongs to, stops both directions at
// once, of a copy too, and the client reads why.
func TestExecCut(t *testing.T) {
	forms := map[string][]string{"command": {"run"}, "copy out": copyOut, "copy in": copyIn}
	ofChild := func(_ *execEnv, k *child) context.CancelCauseFunc { return k.cut }
	ofSession := func(e *execEnv, _ *child) context.CancelCauseFunc { return e.end }
	const terminated, held = "werbot: session closed: terminated", "werbot: session closed: " + gateway.HeldText
	cuts := map[string]struct {
		cut  func(e *execEnv, k *child) context.CancelCauseFunc
		why  error
		told string
	}{
		"child":                    {ofChild, reason("terminated"), terminated},
		"session":                  {ofSession, reason("terminated"), terminated},
		"child of a held server":   {ofChild, gateway.ErrStaleHeld, held},
		"session of a held server": {ofSession, gateway.ErrStaleHeld, held},
	}
	for form, args := range forms {
		for of, c := range cuts {
			t.Run(form+"/"+of, func(t *testing.T) {
				var f flow
				eachWay(t, f.run, func(t *testing.T, e *execEnv, protocol string) {
					f.fromPod.Store(0)
					f.toPod.Store(0)
					done := make(chan error, 1)
					go func() {
						done <- e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdin: ticks{}, Stdout: countTo(&f.fromPod)})
					}()
					require.Eventually(t, func() bool { return f.fromPod.Load() > 10 && f.toPod.Load() > 10 }, 10*time.Second, time.Millisecond, "positive control")
					c.cut(e, e.kids.only(t))(c.why)
					require.EqualError(t, wait(t, done, 5*time.Second), c.told)
					exit, err := e.kids.only(t).end(t)
					require.Error(t, err)
					require.Equal(t, -1, exit)
					l := e.lines(t, 1)[0]
					require.Equal(t, []string{"allow", c.told, ""}, []string{l.Decision, l.Error, l.SHA256})
				})
			})
		}
	}
}

// A command that says nothing ends with its child too.
func TestExecCutQuiet(t *testing.T) {
	quiet := func(ctx context.Context, c *kubetest.Command) error {
		_, _ = io.WriteString(c.Stdout, "x")
		<-ctx.Done()
		return nil
	}
	eachWay(t, quiet, func(t *testing.T, e *execEnv, protocol string) {
		var out atomic.Int64
		done := make(chan error, 1)
		go func() {
			done <- e.at.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: countTo(&out)})
		}()
		require.Eventually(t, func() bool { return out.Load() == 1 }, 10*time.Second, time.Millisecond, "positive control")
		e.kids.only(t).cut(reason("max_duration"))
		require.EqualError(t, wait(t, done, 5*time.Second), "werbot: session closed: max duration")
	})
}

// Not a byte passes a child that is cut while its client goes on: the connection stays
// for a moment to tell why.
func TestExecPassesNothingOnceCut(t *testing.T) {
	var f flow
	eachRaw(t, f.run, func(t *testing.T, e *execEnv, connect func() *rawClient) {
		f.fromPod.Store(0)
		f.toPod.Store(0)
		c := connect()
		go io.Copy(countTo(&f.fromPod), c.out) //nolint:errcheck // ends with the connection
		go func() {
			for c.write([]byte("i")) == nil {
				time.Sleep(time.Millisecond)
			}
		}()
		require.Eventually(t, func() bool { return f.fromPod.Load() > 10 && f.toPod.Load() > 10 }, 10*time.Second, time.Millisecond, "positive control")
		e.kids.only(t).cut(reason("terminated"))
		time.Sleep(300 * time.Millisecond) // what was on its way
		out, in := f.fromPod.Load(), f.toPod.Load()
		e.half().requireEnded(t, 3*time.Second)
		require.Equal(t, []int64{out, in}, []int64{f.fromPod.Load(), f.toPod.Load()})
	})
}

// A recording that fails ends the command, and the client reads why.
func TestExecEndsWhenRecordingFails(t *testing.T) {
	var f flow
	eachWay(t, f.run, func(t *testing.T, e *execEnv, protocol string) {
		e.kids.fail = 20
		var out bytes.Buffer
		require.EqualError(t, e.at.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: &out}), "werbot: session closed: recording unavailable")
		require.Equal(t, 19, out.Len(), "what was recorded, and the write it failed on did not pass")
		exit, _ := e.kids.only(t).end(t)
		require.Equal(t, -1, exit)
	})
}

// So does an output filter that fails, whether the write that failed or the end of the
// child tells of it first.
func TestExecEndsWhenFilterFails(t *testing.T) {
	for _, why := range []error{gateway.ErrFilterFailed, reason(gateway.EndReasonFilterFailed)} {
		var f flow
		e := newExecEnv(t, (*execEnv).overTLS, f.run)
		e.kids.fail, e.kids.lost = 20, why
		require.EqualError(t, e.at.stream(t, "SPDY", execPath, command("run"), remotecommand.StreamOptions{Stdout: io.Discard}), "werbot: PII filter failed")
		require.Equal(t, "werbot: PII filter failed", e.lines(t, 1)[0].Error)
	}
}

// A client that reads nothing while its command writes is idle: the limit of the
// child ends it, for there is no other. One that reads slowly goes on.
func TestExecIdleEndsUnreadClient(t *testing.T) {
	flood := func(_ context.Context, c *kubetest.Command) error {
		echo(c, 5)
		return fill(c.Stdout)
	}
	eachRaw(t, flood, func(t *testing.T, e *execEnv, connect func() *rawClient) {
		e.kids.idle = 800 * time.Millisecond
		c := connect()
		c.requireEcho(t)
		for range 8 { // together longer than the limit
			time.Sleep(150 * time.Millisecond)
			_, err := io.CopyN(io.Discard, c.out, 1<<20)
			require.NoError(t, err)
		}
		c.conn.mu.Lock()
		defer c.conn.mu.Unlock()
		e.half().requireEnded(t, 5*time.Second)
		require.Equal(t, "werbot: session closed: idle timeout", e.lines(t, 1)[0].Error)
	})
}

// It also ends one whose cluster is gone: the write that is left waits for the client.
func TestExecIdleEndsUnreadAfterBreak(t *testing.T) {
	var sent atomic.Int64
	flood := func(_ context.Context, c *kubetest.Command) error {
		echo(c, 5)
		return fill(io.MultiWriter(c.Stdout, countTo(&sent)))
	}
	eachRaw(t, flood, func(t *testing.T, e *execEnv, connect func() *rawClient) {
		kubeproxy.SetEndGrace(t, 100*time.Millisecond)
		e.kids.idle = 2 * time.Second // longer than still takes
		c := connect()
		c.requireEcho(t)
		c.conn.mu.Lock()
		defer c.conn.mu.Unlock()
		still(t, sent.Load) // a full connection: with room in it the end waits stallLimit for the client
		e.up.cut()
		e.half().requireEnded(t, 5*time.Second)
	})
}

// A cluster that breaks the stream leaves a command nobody knows the end of.
func TestExecUpstreamBreakTruncated(t *testing.T) {
	var f flow
	eachWay(t, f.run, func(t *testing.T, e *execEnv, protocol string) {
		var out atomic.Int64
		done := make(chan error, 1)
		go func() {
			done <- e.at.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: countTo(&out)})
		}()
		require.Eventually(t, func() bool { return out.Load() > 10 }, 10*time.Second, time.Millisecond, "positive control")
		e.up.cut()
		require.EqualError(t, wait(t, done, 5*time.Second), "werbot: the stream of the cluster broke")
		exit, err := e.kids.only(t).end(t)
		require.ErrorIs(t, err, kubeproxy.ErrTruncated)
		require.Equal(t, -1, exit)
		require.Equal(t, "truncated: the stream of the cluster broke", e.lines(t, 1)[0].Error)
	})
}

// A client that leaves ends its command and its child session.
func TestExecEndsWhenClientLeaves(t *testing.T) {
	var f flow
	eachRaw(t, f.run, func(t *testing.T, e *execEnv, connect func() *rawClient) {
		c := connect()
		_, err := io.CopyN(io.Discard, c.out, 10)
		require.NoError(t, err)
		require.NoError(t, c.conn.Close())
		e.half().requireEnded(t, 3*time.Second)
		exit, _ := e.kids.only(t).end(t)
		require.Equal(t, -1, exit)
		require.Equal(t, "werbot: the connection was closed", e.lines(t, 1)[0].Error)
	})
}

// A client that opens no stream ends without a child.
func TestExecStreamsNeverOpened(t *testing.T) {
	kubeproxy.SetStreamTimes(t, 0, 0, 300*time.Millisecond)
	e := newExecEnv(t, (*execEnv).overHTTP, shell)
	upgradeSPDY(t, e.half().dial(t))
	e.half().requireEnded(t, 3*time.Second)
	require.Empty(t, e.kids.opened())
	l := e.lines(t, 1)[0]
	require.Equal(t, "truncated: the client did not open its streams", l.Error)
	require.Nil(t, l.Impersonated)
}

// A panic of the gateway ends the connection as a failure, not as a success, and the
// journal has the exec.
func TestExecPanicFails(t *testing.T) {
	e := newExecEnv(t, (*execEnv).overTLS, shell)
	e.kids.opening = func(context.Context, gateway.ChildRequest) error { panic("broken") }
	for protocol := range protocols {
		require.EqualError(t, e.at.stream(t, protocol, execPath, command("echo", "hi"), remotecommand.StreamOptions{Stdout: io.Discard}), "werbot: internal error")
		e.half().requireEnded(t, 3*time.Second)
	}
	for _, l := range e.lines(t, len(protocols)) {
		require.Equal(t, []any{execPath, "werbot: internal error"}, []any{l.Path, l.Error})
		require.Positive(t, l.DurationUS)
	}
	require.Zero(t, e.api.Conns())
}

// Twenty commands at once leave no goroutine (newExecEnv looks for them).
func TestNoGoroutineLeft(t *testing.T) {
	eachWay(t, shell, func(t *testing.T, e *execEnv, protocol string) {
		var all sync.WaitGroup
		for range 20 {
			all.Go(func() {
				var out bytes.Buffer
				if err := e.at.stream(t, protocol, execPath, url.Values{"command": {"echo", "hi"}}, remotecommand.StreamOptions{Stdout: &out}); err != nil || out.String() != "hi\n" {
					t.Error(err, out.String())
				}
			})
		}
		all.Wait()
		for _, k := range e.kids.opened() {
			exit, _ := k.end(t)
			require.Zero(t, exit)
		}
		require.Len(t, e.lines(t, 20), 20)
	})
}
