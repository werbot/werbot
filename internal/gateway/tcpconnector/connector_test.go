package tcpconnector_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/tcp" // the tcp resource type
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/tcpconnector"
)

const waitFor = 5 * time.Second

// listen starts a TCP target; handle serves each accepted connection.
func listen(t *testing.T, handle func(net.Conn)) (addr string, accepts func() int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l, accepts = connectortest.CountAccepts(l)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); handle(c) }()
		}
	}()
	return l.Addr().String(), accepts
}

func resource(addr string) gateway.Resource {
	host, port, _ := net.SplitHostPort(addr)
	cfg := fmt.Sprintf(`{"host":%q,"ports":[{"port":%s}]}`, host, port)
	return gateway.Resource{ID: uuid.New(), Name: "svc", Type: "tcp", Config: []byte(cfg)}
}

func echo(c net.Conn) { _, _ = io.Copy(c, c) }

func TestContract(t *testing.T) {
	registered, ok := gateway.LookupConnector("tcp")
	require.True(t, ok)
	require.Equal(t, tcpconnector.Connector{}, registered)
	addr, accepts := listen(t, echo)
	connectortest.Run(t, tcpconnector.Connector{}, connectortest.Target{
		Resource: resource(addr), Secret: gateway.Secret{Kind: "none", Value: []byte("werbot-tcp-secret")},
		Stream: addr, Accepts: accepts,
	})
}

func TestDialsTarget(t *testing.T) {
	var c gateway.Connector = tcpconnector.Connector{}
	_, ok := c.(gateway.TargetDialer)
	require.True(t, ok)
}

// session returns a Session whose Stream is one end of a loopback TCP pair (it has CloseWrite)
// and the client end.
func session(t *testing.T, addr string) (*gateway.Session, *net.TCPConn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	cc, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	sc, err := l.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close(); _ = sc.Close() })
	d := &net.Dialer{Timeout: waitFor}
	return &gateway.Session{
		ID: uuid.New(), Kind: gateway.KindStream, Resource: resource(addr), Stream: sc, Target: addr,
		Secret: gateway.Secret{Kind: "none", Value: []byte("tcp-secret-value")},
		Dial:   d.DialContext,
	}, cc.(*net.TCPConn)
}

// The client half-closes after "ping"; the target answers "pong" only after it sees EOF.
func TestTCPHalfClose(t *testing.T) {
	addr, _ := listen(t, func(c net.Conn) {
		b, _ := io.ReadAll(c)
		if string(b) == "ping" {
			_, _ = io.WriteString(c, "pong")
		}
	})
	s, client := session(t, addr)
	served := make(chan error, 1)
	go func() { served <- tcpconnector.Connector{}.Serve(t.Context(), s) }()

	_, err := io.WriteString(client, "ping")
	require.NoError(t, err)
	require.NoError(t, client.CloseWrite())
	require.NoError(t, client.SetReadDeadline(time.Now().Add(waitFor)))
	got, err := io.ReadAll(client)
	require.NoError(t, err)
	require.Equal(t, "pong", string(got))
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(waitFor):
		t.Fatal("Serve did not return after both sides closed")
	}
}

// goneClient is the channel of a client that closed it: a write is io.EOF, as
// on an SSH channel, and in is the input that arrived before.
type goneClient struct {
	in     io.Reader
	closed chan struct{}
	once   sync.Once
}

func (c *goneClient) Read(p []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
		return c.in.Read(p)
	}
}
func (*goneClient) Write([]byte) (int, error) { return 0, io.EOF }
func (c *goneClient) Close() error            { c.once.Do(func() { close(c.closed) }); return nil }

// zeros is input without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }

// A session ends soon after its client left, also when the target reads nothing.
func TestTCPClientLeaves(t *testing.T) {
	addr, _ := listen(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "hello")
		<-t.Context().Done()
	})
	s, _ := session(t, addr)
	s.Stream = &goneClient{in: zeros{}, closed: make(chan struct{})}
	served := make(chan error, 1)
	go func() { served <- tcpconnector.Connector{}.Serve(t.Context(), s) }()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(8 * time.Second):
		t.Fatal("the session goes on")
	}
}

// Input that the target still takes arrives after its client has left.
func TestTCPInputAfterLeaving(t *testing.T) {
	const size = 16 << 20 // more than the buffers of the connection
	got := make(chan int64, 1)
	addr, _ := listen(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "hello")
		time.Sleep(time.Second)
		n, _ := io.Copy(io.Discard, c)
		got <- n
	})
	s, _ := session(t, addr)
	s.Stream = &goneClient{in: io.LimitReader(zeros{}, size), closed: make(chan struct{})}
	require.NoError(t, tcpconnector.Connector{}.Serve(t.Context(), s))
	require.Equal(t, int64(size), <-got)
}

// A client that is there gets the whole answer of a target that has closed,
// however long it takes, also when it still sends. The input that was lost is an error.
func TestTCPTargetEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, answer := connectortest.NewSlowClient(), connectortest.LongAnswer()
		addr := "127.0.0.1:1"
		s := &gateway.Session{Kind: gateway.KindStream, Resource: resource(addr), Stream: client, Target: addr,
			Dial: func(context.Context, string, string) (net.Conn, error) {
				return connectortest.NewEndedTarget(func(net.Conn) {}, answer), nil
			}}
		require.ErrorIs(t, tcpconnector.Connector{}.Serve(t.Context(), s), syscall.EPIPE)
		require.True(t, bytes.Equal(answer, client.Got.Bytes()), "%d bytes of %d", client.Got.Len(), len(answer))
	})
}

// A client that has finished its input gets the whole answer, however late it starts.
func TestTCPHalfCloseLateAnswer(t *testing.T) {
	const size = 8 << 20
	addr, _ := listen(t, func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c)
		time.Sleep(6 * time.Second)
		_, _ = io.CopyN(c, zeros{}, size)
	})
	s, client := session(t, addr)
	served := make(chan error, 1)
	go func() { served <- tcpconnector.Connector{}.Serve(t.Context(), s) }()
	require.NoError(t, client.CloseWrite())
	require.NoError(t, client.SetReadDeadline(time.Now().Add(20*time.Second)))
	n, err := io.Copy(io.Discard, client)
	require.NoError(t, err)
	require.Equal(t, int64(size), n)
	require.NoError(t, <-served)
}

func TestTCPDialFailure(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close()) // a closed port
	s, _ := session(t, addr)

	start := time.Now()
	err = tcpconnector.Connector{}.Serve(t.Context(), s)
	require.Error(t, err)
	require.Less(t, time.Since(start), 10*time.Second)
	require.NotContains(t, err.Error(), addr)
	require.NotContains(t, err.Error(), "127.0.0.1")
	require.NotContains(t, err.Error(), string(s.Secret.Value))
}

func TestTCPNoGoroutineLeak(t *testing.T) {
	addr, _ := listen(t, echo)
	base := runtime.NumGoroutine()
	for range 100 {
		s, client := session(t, addr)
		served := make(chan error, 1)
		go func() { served <- tcpconnector.Connector{}.Serve(t.Context(), s) }()
		_, err := io.WriteString(client, "x")
		require.NoError(t, err)
		b := make([]byte, 1)
		_, err = io.ReadFull(client, b)
		require.NoError(t, err)
		require.NoError(t, client.Close())
		require.NoError(t, <-served)
	}
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= base+2 }, waitFor, 10*time.Millisecond,
		"goroutines: %d, base %d", runtime.NumGoroutine(), base)
}

// A cancel closes both sides and is not an error.
func TestTCPCancel(t *testing.T) {
	addr, _ := listen(t, echo)
	s, client := session(t, addr)
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- tcpconnector.Connector{}.Serve(ctx, s) }()
	_, err := io.WriteString(client, "x")
	require.NoError(t, err)
	_, err = io.ReadFull(client, make([]byte, 1))
	require.NoError(t, err)
	cancel()
	require.NoError(t, <-served)
	require.NoError(t, client.SetReadDeadline(time.Now().Add(waitFor)))
	_, err = client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

// A relay panic ends only that session and re-panics on the Serve caller.
func TestTCPRelayPanic(t *testing.T) {
	addr, _ := listen(t, echo)
	s, _ := session(t, addr)
	s.Stream = panicStream{s.Stream}
	var p any
	func() {
		defer func() { p = recover() }()
		_ = tcpconnector.Connector{}.Serve(t.Context(), s)
	}()
	require.Contains(t, fmt.Sprint(p), "fault injected")
	require.False(t, strings.Contains(fmt.Sprint(p), "tcp-secret-value"))
}

type panicStream struct{ io.ReadWriteCloser }

func (panicStream) Read([]byte) (int, error) { panic("fault injected") }

// An input that breaks off is not its end: the target is told only of an end. The gateway
// ends the session before the connector sees the break.
func TestTCPBrokenInput(t *testing.T) {
	addr, _ := listen(t, echo)
	for input, told := range map[error]bool{io.EOF: true, errors.New("broken off"): false} {
		s, _ := session(t, addr)
		ctx, end := context.WithCancel(t.Context())
		defer end()
		s.Stream = readErrStream{s.Stream, func() error {
			if input != io.EOF {
				end()
			}
			return input
		}}
		var target *halfCloser
		dial := s.Dial
		s.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			target = &halfCloser{Conn: c}
			return target, err
		}
		require.NoError(t, tcpconnector.Connector{}.Serve(ctx, s))
		require.Equal(t, told, target.told, "%v", input)
	}
}

// readErrStream is a stream whose Read returns what err returns.
type readErrStream struct {
	io.ReadWriteCloser
	err func() error
}

func (s readErrStream) Read([]byte) (int, error) { return 0, s.err() }

// halfCloser notes CloseWrite and then ends.
type halfCloser struct {
	net.Conn
	told bool
}

func (c *halfCloser) CloseWrite() error {
	c.told = true
	return c.Close()
}
