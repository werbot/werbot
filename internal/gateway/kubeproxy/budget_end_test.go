package kubeproxy_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A client that pauses while everything on the way to it is full gets every byte once it
// goes on, and then the exit code: its command waits at its own limit, or when the
// gateway has nothing left at what each may hold, and that ends nobody.
func TestHeldPausedClientLosesNothing(t *testing.T) {
	const size = 24 << 20 // more than the gateway and the kernel take
	want := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	var wrote atomic.Int64
	run := func(_ context.Context, c *kubetest.Command) error {
		for piece := want; len(piece) > 0; piece = piece[32<<10:] {
			if _, err := c.Stdout.Write(piece[:32<<10]); err != nil {
				return err
			}
			wrote.Add(32 << 10)
		}
		return &kubeproxy.ExitError{Code: 3}
	}
	for name, limit := range map[string]int64{"room": 1 << 40, "no room": 0} {
		t.Run(name, func(t *testing.T) {
			used := kubeproxy.SetHeld(t, limit) // before a session looks at it
			kubeproxy.SetStreamTimes(t, 0, 10*time.Millisecond, 0)
			eachWay(t, run, func(t *testing.T, e *execEnv, protocol string) {
				e.kids.forget = true
				wrote.Store(0)
				out, done := &slowWriter{gate: make(chan struct{})}, make(chan error, 1)
				go func() {
					done <- e.at.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: out})
				}()
				require.Less(t, still(t, wrote.Load), int64(size), "positive control: the output waits")
				require.Equal(t, limit > 0, used() > 0)
				require.Empty(t, e.sink.kept(), "the command goes on")
				close(out.gate)
				require.EqualError(t, wait(t, done, 20*time.Second), "command terminated with exit code 3")
				require.True(t, bytes.Equal(want, out.got.Bytes()), "every byte came")
				require.Empty(t, e.lines(t, 1)[0].Error)
				requireGivenBack(t, used)
			})
		})
	}
}

// requireGivenBack waits until nothing is held: the pod is counted too, for it speaks
// through the code of the gateway, and ends a moment later.
func requireGivenBack(t *testing.T, used func() int64) {
	t.Helper()
	require.Eventually(t, func() bool { return used() == 0 }, 5*time.Second, time.Millisecond)
}

// What waits is given back when the gateway panics in the middle, too.
func TestHeldPanicGivesBack(t *testing.T) {
	used := kubeproxy.SetHeld(t, 1<<40)
	e := newExecEnv(t, (*execEnv).overTLS, shell)
	e.kids.opening = func(context.Context, gateway.ChildRequest) error {
		require.Eventually(t, func() bool { return used() > 0 }, 10*time.Second, time.Millisecond, "positive control")
		panic("broken")
	}
	require.EqualError(t, e.at.stream(t, "SPDY", execPath, command("run"), remotecommand.StreamOptions{Stdin: endless{}, Stdout: io.Discard}), "werbot: internal error")
	e.half().requireEnded(t, 3*time.Second)
	requireGivenBack(t, used)
}

// A frame that comes while its command ends takes nothing: nobody would give it back.
func TestHeldNothingAfterEnd(t *testing.T) {
	used := kubeproxy.SetHeld(t, 1<<40)
	require.ErrorIs(t, kubeproxy.TakeAfterEnd(kubeproxy.FreeHeld), net.ErrClosed)
	require.Zero(t, used())
}

// Short frames count with what they take beside their data.
func TestHeldSmallFramesCount(t *testing.T) {
	kubeproxy.SetHeld(t, 1<<40)
	require.Equal(t, kubeproxy.MaxHeld/257, kubeproxy.TakeUntilFull(1))
}
