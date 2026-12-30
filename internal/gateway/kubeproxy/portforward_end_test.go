package kubeproxy_test

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

// eachTunnel runs f over both entrances with both protocols; serve starts the
// entrance and gives its address.
func eachTunnel(t *testing.T, f func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string)) {
	t.Helper()
	for name, front := range map[string]func(e *forwardEnv, t *testing.T) string{
		"https": func(e *forwardEnv, t *testing.T) string {
			e.serveFront(t)
			return e.front.Listener.Addr().String()
		},
		"werbot connect": func(e *forwardEnv, t *testing.T) string { return e.connectFront(t) },
	} {
		for protocol := range forwardDialers {
			t.Run(name+", "+protocol, func(t *testing.T) {
				f(t, front, protocol)
			})
		}
	}
}

// still waits until n does not change any more.
func still(t *testing.T, n func() int64) int64 {
	t.Helper()
	last, since := n(), time.Now()
	require.Eventually(t, func() bool {
		if now := n(); now != last {
			last, since = now, time.Now()
		}
		return time.Since(since) > 500*time.Millisecond
	}, 30*time.Second, 5*time.Millisecond)
	return last
}

// flood is a pod that echoes on port 80, writes without end on 81 and reads nothing
// on 82 until over is closed.
func flood(over <-chan struct{}) func(port string, conn io.ReadWriteCloser) error {
	return func(port string, conn io.ReadWriteCloser) error {
		switch port {
		case "81":
			for b := bytes.Repeat([]byte("x"), 32<<10); ; {
				if _, err := conn.Write(b); err != nil {
					return nil
				}
			}
		case "82":
			<-over
			_, _ = io.Copy(io.Discard, conn)
			return nil
		}
		return echoPort(port, conn)
	}
}

// The end of the session closes both connections at once, while bytes run, when the
// client reads nothing and when the cluster reads nothing. Neither of those two is
// activity.
func TestPortForwardEndsWithSession(t *testing.T) {
	cases := map[string]func(t *testing.T, e *forwardEnv, tn *tunnel){
		"quiet": func(*testing.T, *forwardEnv, *tunnel) {},
		"running": func(t *testing.T, _ *forwardEnv, tn *tunnel) {
			_, err := io.CopyN(io.Discard, tn.port(t, "81"), 4<<20)
			require.NoError(t, err)
		},
		"unread client": func(t *testing.T, e *forwardEnv, tn *tunnel) {
			tn.port(t, "81")
			tn.conn.mu.Lock()
			t.Cleanup(tn.conn.mu.Unlock)
			still(t, e.touches.Load)
		},
		"unread cluster": func(t *testing.T, e *forwardEnv, tn *tunnel) {
			go fillPort(tn.port(t, "82"))
			still(t, e.touches.Load)
		},
	}
	eachTunnel(t, func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string) {
		for name, prepare := range cases {
			t.Run(name, func(t *testing.T) {
				over := make(chan struct{})
				e := newForward(t, flood(over))
				t.Cleanup(func() { close(over) })
				tn := openTunnel(t, serve(e, t), protocol, 0)
				requireEcho(t, tn.port(t, "80"))
				prepare(t, e, tn)
				require.Len(t, e.waitLines(t, 1, 5*time.Second), 1)
				e.end()
				got := parseLine(t, e.waitLines(t, 2, 900*time.Millisecond)[1])
				require.Equal(t, http.StatusSwitchingProtocols, got.Status)
				require.Eventually(t, func() bool { return e.out.open.Load() == 0 }, time.Second, time.Millisecond, "the connection to the cluster stays")
			})
		}
	})
}

// A client that leaves and a cluster that ends the connection end the port-forward.
func TestPortForwardEndsWithSides(t *testing.T) {
	eachTunnel(t, func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string) {
		for name, end := range map[string]func(e *forwardEnv, tn *tunnel){
			"client":  func(_ *forwardEnv, tn *tunnel) { _ = tn.conn.Close() },
			"cluster": func(e *forwardEnv, _ *tunnel) { e.out.eof() },
		} {
			t.Run(name, func(t *testing.T) {
				e := newForward(t, echoPort)
				tn := openTunnel(t, serve(e, t), protocol, 0)
				requireEcho(t, tn.port(t, "80"))
				end(e, tn)
				e.waitLines(t, 2, 2*time.Second)
				if name == "cluster" {
					_, _ = io.Copy(io.Discard, tn.conn) // ends: the gateway closed it
				}
				require.Eventually(t, func() bool { return e.out.open.Load() == 0 }, time.Second, time.Millisecond)
			})
		}
	})
}

// The pings of kubectl do not keep a quiet port-forward awake; its bytes do.
func TestPortForwardPingsAreNoActivity(t *testing.T) {
	eachTunnel(t, func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string) {
		e := newForward(t, echoPort)
		tn := openTunnel(t, serve(e, t), protocol, 5*time.Millisecond)
		s := tn.port(t, "80")
		requireEcho(t, s)
		quiet := still(t, e.touches.Load)
		read := tn.conn.read.Load()
		require.Eventually(t, func() bool { return tn.conn.read.Load() > read+20*12 }, 10*time.Second, time.Millisecond, "no ping is answered")
		require.Equal(t, quiet, e.touches.Load())
		requireEcho(t, s)
		require.GreaterOrEqual(t, e.touches.Load(), quiet+2, "one for each direction")
	})
}

// fillPort writes to conn until that fails.
func fillPort(conn io.Writer) {
	for b := make([]byte, 32<<10); ; {
		if _, err := conn.Write(b); err != nil {
			return
		}
	}
}

// A side that takes nothing for stallLimit ends the port-forward, so that the end of
// a client is noticed while the cluster reads nothing. The line says which side.
func TestPortForwardStalls(t *testing.T) {
	const byClient, byCluster = "werbot: port-forward closed: the client took no data", "werbot: port-forward closed: the cluster took no data"
	eachTunnel(t, func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string) {
		if protocol != "SPDY" {
			return // the limit does not know the protocol
		}
		for name, tc := range map[string]struct {
			stall   func(t *testing.T, e *forwardEnv, tn *tunnel)
			message string
		}{
			"client left": {func(t *testing.T, e *forwardEnv, tn *tunnel) {
				go fillPort(tn.port(t, "82"))
				still(t, e.touches.Load)
				require.Len(t, e.waitLines(t, 1, 5*time.Second), 1, "ended before the client left")
				require.NoError(t, tn.conn.Close())
			}, byCluster},
			"cluster": {func(t *testing.T, _ *forwardEnv, tn *tunnel) { go fillPort(tn.port(t, "82")) }, byCluster},
			"client": {func(t *testing.T, _ *forwardEnv, tn *tunnel) {
				tn.port(t, "81")
				tn.conn.mu.Lock()
				t.Cleanup(tn.conn.mu.Unlock)
			}, byClient},
		} {
			t.Run(name, func(t *testing.T) {
				kubeproxy.SetStreamTimes(t, 1500*time.Millisecond, 0, 0)
				over := make(chan struct{})
				e := newForward(t, flood(over))
				t.Cleanup(func() { close(over) })
				tn := openTunnel(t, serve(e, t), protocol, 0)
				requireEcho(t, tn.port(t, "80"))
				tc.stall(t, e, tn)
				got := parseLine(t, e.waitLines(t, 2, 10*time.Second)[1])
				require.Equal(t, http.StatusSwitchingProtocols, got.Status)
				require.Equal(t, tc.message, got.Error)
				require.Eventually(t, func() bool { return e.out.open.Load() == 0 }, time.Second, time.Millisecond, "the connection to the cluster stays")
			})
		}
	})
}

// A quiet port-forward and one whose client reads slowly go on for longer than
// stallLimit: only a write without progress counts.
func TestPortForwardSlowGoesOn(t *testing.T) {
	eachTunnel(t, func(t *testing.T, serve func(*forwardEnv, *testing.T) string, protocol string) {
		if protocol != "SPDY" {
			return // the limit does not know the protocol
		}
		kubeproxy.SetStreamTimes(t, time.Second, 0, 0)
		e := newForward(t, flood(nil))
		tn := openTunnel(t, serve(e, t), protocol, 0)
		time.Sleep(1500 * time.Millisecond) // quiet: nothing to wait for but time
		requireEcho(t, tn.port(t, "80"))
		full := tn.port(t, "81")
		for range 8 { // together longer than the limit
			time.Sleep(250 * time.Millisecond)
			_, err := io.CopyN(io.Discard, full, 1<<20)
			require.NoError(t, err)
		}
		require.Len(t, e.waitLines(t, 1, 5*time.Second), 1)
		e.end()
		e.waitLines(t, 2, 5*time.Second) // before the limit is set back
	})
}

// leftWriter is a client that left at the moment of the switch.
type leftWriter struct{ *httptest.ResponseRecorder }

func (leftWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, other := net.Pipe()
	_, _ = c.Close(), other.Close()
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// When the client cannot be switched after the cluster was, the connection to the
// cluster does not stay; one that left gets no second answer.
func TestPortForwardClientNotSwitched(t *testing.T) {
	for name, tc := range map[string]struct {
		writer func(rec *httptest.ResponseRecorder) http.ResponseWriter
		status int // of the line
		body   bool
	}{
		"not possible": {func(rec *httptest.ResponseRecorder) http.ResponseWriter { return rec }, http.StatusServiceUnavailable, true},
		"left":         {func(rec *httptest.ResponseRecorder) http.ResponseWriter { return leftWriter{rec} }, http.StatusSwitchingProtocols, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newForward(t, echoPort)
			e.serveFront(t)
			r, rec := httptest.NewRequest(http.MethodPost, forwardPath, nil).WithContext(e.ctx), httptest.NewRecorder()
			for _, h := range forwardSPDY {
				name, value, _ := strings.Cut(h, ": ")
				r.Header.Set(name, value)
			}
			e.front.Config.Handler.ServeHTTP(tc.writer(rec), r)
			require.Zero(t, e.out.open.Load(), "closed before the place is free")
			require.Equal(t, tc.body, rec.Body.Len() > 0)
			require.Equal(t, tc.status, parseLine(t, e.waitLines(t, 2, 5*time.Second)[1]).Status)
		})
	}
}
