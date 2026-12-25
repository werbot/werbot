package kubeproxy_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

const switched = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\nX-Stream-Protocol-Version: v4.channel.k8s.io\r\n\r\n"

// rawCluster answers an exec with first and leaves the connection to run.
func rawCluster(first string, run func(r *http.Request, c net.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close() //nolint:errcheck // often closed already
		if _, err := io.WriteString(c, first); err == nil {
			run(r, c)
		}
	}
}

// silent answers with first and does nothing more.
func silent(first string, arrived chan<- struct{}) http.HandlerFunc {
	return rawCluster(first, func(_ *http.Request, c net.Conn) {
		arrived <- struct{}{}
		_, _ = io.Copy(io.Discard, c)
	})
}

// requireExecEnds runs command, which h answers after arrived, until its context
// ends, or until upgradeWait when bound is set.
func requireExecEnds(t *testing.T, h http.HandlerFunc, arrived <-chan struct{}, command string, bound time.Duration) {
	t.Helper()
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: h}})
	c := e.cluster(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if bound > 0 {
		kubeproxy.SetStreamTimes(t, 0, 0, bound)
	}
	done := make(chan error, 1)
	go func() {
		done <- c.Exec(ctx, e.call(t, []string{command}), kubeproxy.Streams{Stdout: io.Discard})
	}()
	<-arrived
	if bound == 0 {
		select {
		case <-done:
			t.Fatal("the exec ended before its context")
		case <-time.After(100 * time.Millisecond):
		}
		cancel()
		require.ErrorIs(t, wait(t, done, 3*time.Second), context.Canceled)
		return
	}
	err := wait(t, done, 3*time.Second)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireSays(t, err, "werbot: kubernetes API unavailable: no answer in time")
}

func TestExecEndsWithContext(t *testing.T) {
	arrived := make(chan struct{}, 1)
	running := kubetest.Exec(func(ctx context.Context, _ *kubetest.Command) error {
		arrived <- struct{}{}
		<-ctx.Done()
		return nil
	})
	t.Run("no answer", func(t *testing.T) {
		noNewGoroutines(t)
		requireExecEnds(t, silent("", arrived), arrived, "answers", 0)
	})
	t.Run("no answer in time", func(t *testing.T) {
		noNewGoroutines(t)
		requireExecEnds(t, silent("", arrived), arrived, "answers", 300*time.Millisecond)
	})
	t.Run("no stream", func(t *testing.T) {
		noNewGoroutines(t)
		requireExecEnds(t, silent(switched, arrived), arrived, "opens", 0)
	})
	t.Run("no stream in time", func(t *testing.T) {
		noNewGoroutines(t)
		requireExecEnds(t, silent(switched, arrived), arrived, "opens", 300*time.Millisecond)
	})
	t.Run("running", func(t *testing.T) {
		noNewGoroutines(t)
		requireExecEnds(t, running, arrived, "runs", 0)
	})
}

// A cluster that leaves in the middle of a command is no end of the command.
func TestExecTruncated(t *testing.T) {
	noNewGoroutines(t)
	leave := make(chan struct{})
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: kubetest.Exec(func(ctx context.Context, c *kubetest.Command) error {
		_, _ = io.WriteString(c.Stdout, "half")
		<-leave
		<-ctx.Done()
		return nil
	})}})
	var conn net.Conn
	dial := e.session.Dial
	e.session.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		conn = c
		return c, err
	}
	c := e.cluster(t)
	out := &signalWriter{wrote: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.Exec(t.Context(), e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: out}) }()
	<-out.wrote
	require.NoError(t, conn.Close())
	close(leave)
	err := wait(t, done, 3*time.Second)
	require.ErrorIs(t, err, kubeproxy.ErrTruncated)
	require.Equal(t, "half", out.got.String())
	requireSays(t, err, "werbot: the stream of the cluster broke")
}

// Nobody writes to an output any more once Exec returned.
func TestExecEndsAfterLastWrite(t *testing.T) {
	noNewGoroutines(t)
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: kubetest.Exec(func(_ context.Context, c *kubetest.Command) error {
		return fill(c.Stdout)
	})}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var writing atomic.Bool
	err := e.cluster(t).Exec(ctx, e.call(t, []string{"x"}), kubeproxy.Streams{Stdout: writerFunc(func([]byte) error {
		writing.Store(true)
		defer writing.Store(false)
		cancel()
		time.Sleep(200 * time.Millisecond)
		return nil
	})})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, writing.Load())
}

// signalWriter closes wrote with the first byte.
type signalWriter struct {
	got   bytes.Buffer
	wrote chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	if w.got.Len() == 0 && len(p) > 0 {
		defer close(w.wrote)
	}
	return w.got.Write(p)
}

// An output nobody takes ends the exec; an input that breaks does not end as one
// that is over: the command would take half of it for the whole.
func TestExecClientSideFails(t *testing.T) {
	noNewGoroutines(t)
	input := make(chan error, 1)
	e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: kubetest.Exec(func(_ context.Context, c *kubetest.Command) error {
		if c.Args[0] == "write" {
			return fill(c.Stdout)
		}
		_, err := io.Copy(io.Discard, c.Stdin)
		input <- err
		return nil
	})}})
	kubeproxy.SetEndGrace(t, 10*time.Second)
	c, broken, begun := e.cluster(t), errors.New("broken"), time.Now()
	require.ErrorIs(t, c.Exec(t.Context(), e.call(t, []string{"write"}), kubeproxy.Streams{Stdout: writerFunc(func([]byte) error {
		time.Sleep(50 * time.Millisecond) // more output waits behind this one
		return broken
	})}), broken)
	require.Less(t, time.Since(begun), 5*time.Second, "no output is left to wait for")

	require.NoError(t, c.Exec(t.Context(), e.call(t, []string{"read"}, "stdin"), kubeproxy.Streams{Stdin: strings.NewReader("all"), Stdout: io.Discard}))
	require.NoError(t, <-input, "positive control: the end of the input")

	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.Exec(ctx, e.call(t, []string{"read"}, "stdin"), kubeproxy.Streams{Stdin: r, Stdout: io.Discard})
	}()
	_, err := io.WriteString(w, "half")
	require.NoError(t, err)
	require.NoError(t, w.CloseWithError(broken))
	select {
	case <-input:
		t.Fatal("the command took a broken input for a whole one")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	require.ErrorIs(t, wait(t, done, 3*time.Second), context.Canceled)
	require.Error(t, <-input)
}
