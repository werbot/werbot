package kubeproxy_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A command over werbot connect is counted with the window of its SSH channel, with an
// input and without one, and the same command over https is not. All of it comes back.
func TestCommandCost(t *testing.T) {
	for entrance, more := range map[string]int64{"front": 0, "stream": kubeproxy.SSHWindow} {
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
					require.Equal(t, []int64{cost + more, 1}, []int64{used(), int64(live())})
					approved()
					require.NoError(t, wait(t, done, 5*time.Second))
					e.half().requireEnded(t, 5*time.Second)
					require.Equal(t, []int64{0, 0}, []int64{used(), int64(live())})
				})
			}
		}
	}
}

// The window is counted with no less than it takes: what a client sent on a channel that
// nobody reads.
func TestSSHWindowCounted(t *testing.T) {
	const channels = 16
	accepted := make(chan struct{})
	conn := sshPair(t, func(c gossh.NewChannel) {
		_, reqs, err := c.Accept() // reads nothing
		if err == nil {
			go gossh.DiscardRequests(reqs)
			accepted <- struct{}{}
		}
	})
	var writers []io.Writer
	for range channels {
		ch, reqs, err := conn.OpenChannel("direct-tcpip", nil)
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
		<-accepted
		writers = append(writers, ch)
	}
	piece, before := make([]byte, 32<<10), liveHeap() // as kubectl and werbot connect write
	var sent atomic.Int64
	for _, w := range writers {
		go func() {
			for {
				n, err := w.Write(piece)
				if sent.Add(int64(n)); err != nil {
					return
				}
			}
		}()
	}
	still(t, sent.Load)
	held := (liveHeap() - before) / channels
	t.Logf("%d KiB for a channel, counted with %d KiB", held>>10, kubeproxy.SSHWindow>>10)
	require.Greater(t, held, int64(2<<20), "positive control: the window is full")
	require.LessOrEqual(t, held, int64(kubeproxy.SSHWindow))
}

// sshPair is an SSH connection whose other end gives its channels to serve.
func sshPair(t *testing.T, serve func(gossh.NewChannel)) *gossh.Client {
	t.Helper()
	noNewGoroutines(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	key, err := gossh.NewSignerFromKey(private)
	require.NoError(t, err)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		cfg := &gossh.ServerConfig{NoClientAuth: true}
		cfg.AddHostKey(key)
		_, chans, reqs, err := gossh.NewServerConn(c, cfg)
		if err != nil {
			return
		}
		go gossh.DiscardRequests(reqs)
		for ch := range chans {
			serve(ch)
		}
	}()
	c, err := gossh.Dial("tcp", ln.Addr().String(), &gossh.ClientConfig{HostKeyCallback: gossh.FixedHostKey(key.PublicKey()), Timeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(); _ = ln.Close() })
	return c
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
	for limit, want := range map[string]string{"off": "limits 640 128\n", "256MiB": "limits 96 32\n"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLimitsOfProcess$") //nolint:gosec // itself
		cmd.Env = append(os.Environ(), limitsOf+"=1", "GOMEMLIMIT="+limit)
		out, err := cmd.Output()
		require.NoError(t, err)
		require.Contains(t, string(out), want, limit)
	}
}
