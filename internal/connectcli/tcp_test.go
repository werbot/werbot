package connectcli

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// failingListener fails Accept with EMFILE fails times, then is closed.
type failingListener struct {
	net.Listener
	fails, calls int
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.calls++
	if l.calls <= l.fails {
		return nil, syscall.EMFILE
	}
	return nil, net.ErrClosed
}

// An Accept error other than a closed listener is retried after a pause.
func TestAcceptRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := &failingListener{fails: 3}
		(&binding{ln: ln}).serveTCP(context.Background())
		assert.Equal(t, 4, ln.calls)
	})
}

// stream serves a direct-tcpip channel with f.target.
func (f *fakeGateway) stream(_ *ssh.Server, _ *gossh.ServerConn, nc gossh.NewChannel, _ ssh.Context) {
	ch := f.accept(nc)
	if ch == nil {
		return
	}
	f.streams.Add(1)
	defer ch.Close() //nolint:errcheck // test server
	f.mu.Lock()
	target := f.target
	f.mu.Unlock()
	if target != nil {
		target(ch)
		return
	}
	_, _ = io.Copy(ch, ch)
	_ = ch.CloseWrite()
}

func (f *fakeGateway) serve(target func(gossh.Channel)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.target = target
}

// startTarget is a Run with one port whose streams target serves, and its address.
func startTarget(t *testing.T, target func(gossh.Channel)) (*fakeGateway, *running, string) {
	t.Helper()
	port := freePortNum(t)
	f, cfg := testSetup(t, tcpInfo, strconv.Itoa(int(port))+":pg")
	f.serve(target)
	r := startRun(t, cfg)
	return f, r, r.ready(t, "pg", port, "tcp")
}

// deaf reads nothing and sends a line every 10 ms until the channel closes, then closes ended.
func deaf(ended chan<- struct{}) func(gossh.Channel) {
	return func(ch gossh.Channel) {
		defer close(ended)
		for {
			if _, err := io.WriteString(ch, "0123456789abcde\n"); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// fill reads all output of c and sends input until nothing more is taken for 300 ms.
func fill(t *testing.T, c net.Conn) {
	t.Helper()
	go func() { _, _ = io.Copy(io.Discard, c) }()
	for b := make([]byte, 64<<10); ; {
		require.NoError(t, c.SetWriteDeadline(time.Now().Add(300*time.Millisecond)))
		if _, err := c.Write(b); err != nil {
			require.ErrorIs(t, err, os.ErrDeadlineExceeded, "the input waits")
			return
		}
	}
}

// noneLeft waits until no more than base goroutines run. It polls by itself:
// assert.Eventually has goroutines of its own.
func noneLeft(t *testing.T, base int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > base && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines are left")
}

func within(t *testing.T, d time.Duration, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: not within %v", what, d)
	}
}

// The channel closes soon after the local program left, also when the target
// reads nothing and the program's input still waits. Nothing is left of it and
// the port goes on.
func TestConnectProgramLeaves(t *testing.T) {
	ended := make(chan struct{})
	f, _, addr := startTarget(t, nil)
	base := runtime.NumGoroutine()
	f.serve(deaf(ended))
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	fill(t, c)
	require.NoError(t, c.Close())
	within(t, LeaveDrain+3*time.Second, ended, "the channel closes")
	noneLeft(t, base)
	f.serve(nil)
	pingEventually(t, addr)
}

// The end of Run does not wait for a program that left.
func TestConnectProgramLeavesThenCancel(t *testing.T) {
	ended := make(chan struct{})
	_, r, addr := startTarget(t, deaf(ended))
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	fill(t, c)
	require.NoError(t, c.Close())
	time.Sleep(100 * time.Millisecond) // the next line of the target finds the program gone
	require.NoError(t, r.stop(t))
	within(t, time.Second, ended, "the channel closes")
}

// Input that the target still takes arrives after the program has left.
func TestConnectInputAfterLeaving(t *testing.T) {
	read, got := make(chan struct{}), make(chan int, 1)
	_, _, addr := startTarget(t, func(ch gossh.Channel) {
		_, _ = io.WriteString(ch, "hello\n")
		<-read
		for range 5 { // the program is gone: the first line brings the reset, the next one fails
			_, _ = io.WriteString(ch, "late\n")
			time.Sleep(200 * time.Millisecond)
		}
		b, _ := io.ReadAll(ch)
		got <- len(b)
	})
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	_, err = io.ReadFull(c, make([]byte, 6))
	require.NoError(t, err)
	input := make([]byte, 2<<20+64<<10) // more than the window of the channel (2 MiB)
	_, err = c.Write(input)
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond) // the kernel hands the rest over
	require.NoError(t, c.Close())
	close(read)
	select {
	case n := <-got:
		assert.Equal(t, len(input), n)
	case <-time.After(10 * time.Second):
		t.Fatal("the target got no end of input")
	}
}

// A program that has finished its input gets the whole answer, also a long one
// that starts later than LeaveDrain.
func TestConnectHalfCloseLateAnswer(t *testing.T) {
	answer := bytes.Repeat([]byte("0123456789abcde\n"), 8<<20/16)
	_, _, addr := startTarget(t, func(ch gossh.Channel) {
		_, _ = io.Copy(io.Discard, ch)
		time.Sleep(LeaveDrain + time.Second)
		_, _ = ch.Write(answer)
	})
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	require.NoError(t, c.SetDeadline(time.Now().Add(LeaveDrain+20*time.Second)))
	_, err = io.WriteString(c, "request")
	require.NoError(t, err)
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	got, err := io.ReadAll(c)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(answer, got), "got %d bytes of %d", len(got), len(answer))
}

// A target that has finished its output still gets input, however late.
func TestConnectTargetHalfCloseLateInput(t *testing.T) {
	got := make(chan string, 1)
	_, _, addr := startTarget(t, func(ch gossh.Channel) {
		_ = ch.CloseWrite()
		b, _ := io.ReadAll(ch)
		got <- string(b)
	})
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	_, err = c.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	time.Sleep(LeaveDrain + time.Second)
	_, err = io.WriteString(c, "late")
	require.NoError(t, err)
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	select {
	case s := <-got:
		assert.Equal(t, "late", s)
	case <-time.After(5 * time.Second):
		t.Fatal("the target got no end of input")
	}
}

// The end of Run does not wait for a program that reads nothing.
func TestConnectCancelWhileOutputWaits(t *testing.T) {
	ended := make(chan struct{})
	_, r, addr := startTarget(t, func(ch gossh.Channel) { defer close(ended); _, _ = io.Copy(ch, zeros{}) })
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close()                    //nolint:errcheck // test client
	time.Sleep(500 * time.Millisecond) // the output fills the buffers
	require.NoError(t, r.stop(t))
	within(t, time.Second, ended, "the channel closes")
}

// A channel that the target closes ends the connection at once, with all its
// output, whether input waits or the program sends none.
func TestConnectTargetEnds(t *testing.T) {
	// what one segment of the connection holds: a reset may cut the rest
	answer := bytes.Repeat([]byte("0123456789abcde\n"), 16<<10/16)
	for name, input := range map[string]io.Reader{"input waits": zeros{}, "no input": strings.NewReader("")} {
		t.Run(name, func(t *testing.T) {
			stop := make(chan struct{})
			_, _, addr := startTarget(t, func(ch gossh.Channel) {
				<-stop
				_, _ = ch.Write(answer)
			})
			base := runtime.NumGoroutine()
			c, err := net.Dial("tcp", addr)
			require.NoError(t, err)
			defer c.Close() //nolint:errcheck // test client
			go func() { _, _ = io.Copy(c, input) }()
			time.Sleep(500 * time.Millisecond) // the input fills the window
			close(stop)
			require.NoError(t, c.SetDeadline(time.Now().Add(LeaveDrain-time.Second)))
			got := make([]byte, len(answer))
			_, err = io.ReadFull(c, got)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(answer, got))
			noneLeft(t, base)
		})
	}
}

// zeros is data without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }
