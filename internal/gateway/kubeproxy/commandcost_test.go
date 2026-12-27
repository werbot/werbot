package kubeproxy_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A command is counted the same over https and over werbot connect, whose SSH channel the
// window budget counts, with an input and without one. All of it comes back.
func TestCommandCost(t *testing.T) {
	for _, entrance := range []string{"front", "stream"} {
		for protocol := range protocols {
			for _, stdin := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stdin %t", entrance, protocol, stdin), func(t *testing.T) {
					used, live := kubeproxy.SetCommands(t, 1<<40)
					e := newExecEnv(t, execEntrances[entrance], shell)
					asked, approve := make(chan struct{}), make(chan struct{})
					approved := sync.OnceFunc(func() { close(approve) })
					defer approved()
					e.kids.opening = func(context.Context, gateway.ChildRequest) error { close(asked); <-approve; return nil }
					o := remotecommand.StreamOptions{Stdout: io.Discard}
					if stdin {
						o.Stdin = ticks{}
					}
					done := make(chan error, 1)
					go func() { done <- e.at.stream(t, protocol, execPath, command("echo", "hi"), o) }()
					<-asked
					cost := int64(kubeproxy.WebSocketCommand)
					if protocol == "SPDY" {
						cost = kubeproxy.SPDYCommand
					}
					require.Equal(t, []int64{cost, 1}, []int64{used(), int64(live())})
					approved()
					require.NoError(t, wait(t, done, 5*time.Second))
					e.half().requireEnded(t, 5*time.Second)
					require.Equal(t, []int64{0, 0}, []int64{used(), int64(live())})
				})
			}
		}
	}
}

// A command is over for its memory when its client left: until then the connection and
// what takes most of it are still there.
func TestCommandCountsUntilClientLeaves(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(*testing.T, *half) *rawClient) {
		used, live := kubeproxy.SetCommands(t, 1<<40)
		e := newExecEnv(t, (*execEnv).overHTTP, func(_ context.Context, c *kubetest.Command) error { echo(c, 5); return nil })
		c := connect(t, e.half())
		counted := used()
		c.requireEcho(t)
		code, _ := e.kids.opened()[0].end(t)
		require.Zero(t, code)
		require.Never(t, func() bool { return used() != counted || live() != 1 }, 100*time.Millisecond, time.Millisecond)
		require.Positive(t, counted)
		require.NoError(t, c.conn.Close())
		e.half().requireEnded(t, 5*time.Second)
		require.Equal(t, []int64{0, 0}, []int64{used(), int64(live())})
	})
}

const limitsOf = "KUBEPROXY_TEST_LIMITS"

// The limits of a process are those of its GOMEMLIMIT.
func TestLimitsOfProcess(t *testing.T) {
	if os.Getenv(limitsOf) != "" {
		commands, queues := kubeproxy.Limits()
		fmt.Printf("limits %d %d\n", commands>>20, queues>>20)
		return
	}
	for limit, want := range map[string]string{"off": "limits 288 96\n", "256MiB": "limits 72 24\n"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLimitsOfProcess$") //nolint:gosec // itself
		cmd.Env = append(os.Environ(), limitsOf+"=1", "GOMEMLIMIT="+limit)
		out, err := cmd.Output()
		require.NoError(t, err)
		require.Contains(t, string(out), want, limit)
	}
}
