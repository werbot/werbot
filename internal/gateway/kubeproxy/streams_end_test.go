package kubeproxy_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// Each test here first passes a line through the streams, then ends them in one
// way; the request must end, and no goroutine may stay.

func eachClient(t *testing.T, test func(t *testing.T, connect func(t *testing.T, h *half) *rawClient)) {
	for name, connect := range rawClients {
		t.Run(name, func(t *testing.T) { test(t, connect) })
	}
}

// fill writes until it fails.
func fill(w io.Writer) error {
	b := make([]byte, 32<<10)
	for {
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
}

func TestStreamsEndWithSession(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		kubeproxy.SetEndGrace(t, 50*time.Millisecond)
		input := make(chan error, 1)
		h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
			echo(c, 5)
			go func() { _, err := c.Stdin.Read(make([]byte, 1)); input <- err }()
			<-ctx.Done()
			return &kubeproxy.StatusError{Code: 403, Reason: "Forbidden", Message: "the session ended"}
		})
		c := connect(t, h)
		c.requireEcho(t)
		h.end()
		h.requireEnded(t, 3*time.Second)
		err := wait(t, input, time.Second)
		require.Error(t, err)
		require.NotErrorIs(t, err, io.EOF, "the input was cut, it did not end")
	})
}

// The command waits for nothing but its context when the client is gone. Which of
// the goroutines sees that first is left to chance, so it leaves many times.
func TestStreamsEndWhenClientLeaves(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		for range 50 {
			input := make(chan error, 1)
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
				echo(c, 5)
				_, err := io.Copy(io.Discard, c.Stdin)
				input <- err
				<-ctx.Done()
				return ctx.Err()
			})
			c := connect(t, h)
			c.requireEcho(t)
			require.NoError(t, c.conn.Close())
			h.requireEnded(t, 3*time.Second)
			require.Error(t, <-input, "a cut input is not a whole one")
		}
	})
}

// A client that leaves is found also when its input waits and nobody reads the
// connection.
func TestStreamsEndWhenClientLeavesUnread(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		kubeproxy.SetStreamTimes(t, 0, 20*time.Millisecond, 0)
		h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
			echo(c, 5)
			<-ctx.Done()
			return ctx.Err()
		})
		c := connect(t, h)
		c.requireEcho(t)
		stuck := make(chan error, 1)
		go func() { stuck <- fill(writerFunc(c.write)) }()
		select {
		case <-stuck:
			t.Fatal("the input is read")
		case <-h.ended:
			t.Fatal("a client that is there was taken for gone")
		case <-time.After(500 * time.Millisecond): // a full connection: nothing to wait for but time
		}
		require.NoError(t, c.conn.Close())
		h.requireEnded(t, 3*time.Second)
		require.Error(t, <-stuck)
	})
}

type writerFunc func(p []byte) error

func (f writerFunc) Write(p []byte) (int, error) { return len(p), f(p) }

// A client may pause as long as it likes while its command runs: kubectl over SPDY
// takes an output that is cut for a whole one.
func TestStreamsWaitForClientThatPauses(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		const limit, size = 50 * time.Millisecond, 8 << 20 // more than the kernel takes
		kubeproxy.SetStreamTimes(t, limit, 0, 0)
		paused, wrote := make(chan struct{}), make(chan error, 1)
		h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
			echo(c, 5)
			<-paused
			wrote <- write(c, size)
			<-ctx.Done()
			return nil
		})
		c := connect(t, h)
		c.requireEcho(t)
		c.conn.mu.Lock()
		close(paused)
		select {
		case <-wrote:
			t.Error("the output does not wait for the client")
		case <-h.ended:
			t.Error("the pause ended the command")
		case <-time.After(10 * limit):
		}
		c.conn.mu.Unlock()
		n, err := io.CopyN(io.Discard, c.out, size)
		require.NoError(t, err)
		require.EqualValues(t, size, n)
		require.NoError(t, <-wrote)
		require.NoError(t, c.conn.Close())
		h.requireEnded(t, 3*time.Second)
	})
}

// The end of a command waits stallLimit for a client that reads nothing, also when
// the connection takes no byte of the farewell.
func TestFinishBounded(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		const limit = 300 * time.Millisecond
		kubeproxy.SetStreamTimes(t, limit, 0, 0)
		paused, over := make(chan struct{}), make(chan time.Time, 1)
		h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
			echo(c, 5)
			<-paused
			go fill(c.Stdout) //nolint:errcheck // what the command left behind; ends with the connection
			time.Sleep(100 * time.Millisecond)
			over <- time.Now()
			return nil
		})
		c := connect(t, h)
		c.requireEcho(t)
		c.conn.mu.Lock()
		defer c.conn.mu.Unlock()
		close(paused)
		h.requireEnded(t, 3*time.Second)
		require.GreaterOrEqual(t, time.Since(<-over), limit, "the client had its time")
	})
}

// The end of the session does not wait for such a client.
func TestStreamsEndWithSessionUnread(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		kubeproxy.SetEndGrace(t, 50*time.Millisecond)
		h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
			echo(c, 5)
			return fill(c.Stdout)
		})
		c := connect(t, h)
		c.requireEcho(t)
		c.conn.mu.Lock()
		defer c.conn.mu.Unlock()
		select {
		case <-h.ended:
			t.Fatal("the command ended before the session")
		case <-time.After(150 * time.Millisecond):
		}
		h.end()
		h.requireEnded(t, 3*time.Second)
	})
}

// So does the end of a session under it, which leaves the request alone. A stop
// before that keeps the connection.
func TestStreamsEndWithOtherContext(t *testing.T) {
	for name, stopped := range map[string]bool{"ends": false, "stopped": true} {
		t.Run(name, func(t *testing.T) {
			kubeproxy.SetEndGrace(t, 50*time.Millisecond)
			noNewGoroutines(t)
			set, ended, freed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			child, cut := context.WithCancel(t.Context())
			defer cut()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				s, _, err := kubeproxy.AcceptStreams(w, r, kubeproxy.StreamOptionsOf(r.URL.Query()))
				if err != nil {
					freed <- err
					return
				}
				if stop := s.EndWith(child); stopped {
					stop()
				}
				close(set)
				freed <- fill(s.Stdout)
				s.Finish(child.Err())
			}))
			defer srv.Close()
			h := &half{addr: srv.Listener.Addr().String(), ended: ended}
			c := rawWebSocket(t, h)
			c.conn.mu.Lock()
			defer c.conn.mu.Unlock()
			select {
			case <-set: // a stop after the end of child comes too late
			case <-ended:
				t.Fatal("the streams were not accepted: ", <-freed)
			}
			cut()
			if stopped {
				select {
				case <-ended:
					t.Error("the connection ended")
				case <-time.After(200 * time.Millisecond):
				}
				require.NoError(t, c.conn.Close())
			}
			h.requireEnded(t, 3*time.Second)
			require.Error(t, <-freed)
		})
	}
}

// A client that stops in the middle of a message holds neither its command nor the
// connection.
func TestStreamsEndWithCommandMidMessage(t *testing.T) {
	begun := map[string][]byte{"WebSocket": {0x82, 0xfe, 0x10, 0x00, 1, 2, 3, 4, 1, 2}, "SPDY": {0, 0, 0, 3, 0, 0, 0x10, 0, 'x'}} // 4 KiB announced
	for name, connect := range rawClients {
		t.Run(name, func(t *testing.T) {
			kubeproxy.SetStreamTimes(t, 300*time.Millisecond, 0, 0)
			over := make(chan struct{})
			h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
				echo(c, 5)
				<-over
				return nil
			})
			c := connect(t, h)
			c.requireEcho(t)
			_, err := c.conn.Write(begun[name])
			require.NoError(t, err)
			close(over)
			h.requireEnded(t, 3*time.Second)
		})
	}
}

// A client that is slow to read gets the output to its last byte, also after the
// command ended.
func TestLastOutputWaitsForClient(t *testing.T) {
	eachClient(t, func(t *testing.T, connect func(t *testing.T, h *half) *rawClient) {
		kubeproxy.SetEndGrace(t, 50*time.Millisecond)
		paused, wrote := make(chan struct{}), make(chan struct{})
		h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
			echo(c, 5)
			<-paused
			defer close(wrote)
			return write(c, tailSize)
		})
		c := connect(t, h)
		c.requireEcho(t)
		c.conn.mu.Lock()
		close(paused)
		<-wrote
		require.NoError(t, c.write([]byte("more"))) // comes after the end of the command
		select {
		case <-h.ended:
			t.Error("the connection is closed before the output is read")
		case <-time.After(200 * time.Millisecond):
		}
		c.conn.mu.Unlock()
		n, _ := io.CopyN(io.Discard, c.out, tailSize)
		require.EqualValues(t, tailSize, n)
		require.NoError(t, c.conn.Close())
		h.requireEnded(t, 3*time.Second)
	})
}
