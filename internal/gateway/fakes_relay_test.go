package gateway

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// relayIP is the address of the SSH client behind a relayed stream.
const relayIP = "203.0.113.7"

// sshStream is a relayed stream with an SSH client at its other end.
type sshStream struct {
	*fakeStream
	sent chan []byte  // what the gateway wrote
	lag  atomic.Int64 // how long a client's write is on its way, a time.Duration
}

// Read goes on for the round trip to the client after the context ended, as
// tunnelClient's stream does until the other side ends it.
func (s *sshStream) Read() ([]byte, int, int, *gatewayv1.ModeratorCommand, error) {
	select {
	case f := <-s.in:
		return f.data, f.cols, f.rows, f.cmd, f.err
	case <-s.ctx.Done():
	}
	select {
	case f := <-s.in:
		return f.data, f.cols, f.rows, f.cmd, f.err
	case <-time.After(2 * time.Duration(s.lag.Load())):
		return nil, 0, 0, nil, s.ctx.Err()
	}
}

func (s *sshStream) Write(p []byte) error {
	s.lagged()
	select {
	case s.sent <- bytes.Clone(p): // the tunnel marshals p before Write returns
		return nil
	case <-s.closed:
		return errStreamClosed
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

// isClosed reports whether the gateway closed s.
func (s *sshStream) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// clientEnd is an sshStream seen from its client.
type clientEnd struct{ *sshStream }

func (c clientEnd) Read() ([]byte, int, int, *gatewayv1.ModeratorCommand, error) {
	select {
	case b := <-c.sent:
		return b, 0, 0, nil, nil
	case <-c.closed:
	case <-c.ctx.Done():
	}
	select {
	case b := <-c.sent: // written before the close
		return b, 0, 0, nil, nil
	default:
		return nil, 0, 0, nil, streamCloseError{reason: "closed"}
	}
}

func (c clientEnd) Write(p []byte) error {
	f := frame{data: bytes.Clone(p)}
	if lag := time.Duration(c.lag.Load()); lag > 0 {
		time.AfterFunc(lag, func() { c.in <- f })
		return nil
	}
	select {
	case c.in <- f:
		return nil
	case <-c.closed:
		return errStreamClosed
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

// relayClient is the connection of the SSH client; Close ends the stream from its side.
type relayClient struct {
	net.Conn
	s *sshStream
}

func (c relayClient) Close() error {
	select {
	case c.s.in <- browserClosed:
	case <-c.s.closed:
	case <-c.s.ctx.Done():
	}
	return c.Conn.Close()
}

// relayControl opens every stream as an sshStream.
type relayControl struct {
	*fakeWebControl
	streams chan *sshStream
}

func (c relayControl) OpenStream(ctx context.Context, ticket uuid.UUID) (relayStream, error) {
	if _, err := c.fakeWebControl.OpenStream(ctx, ticket); err != nil {
		return nil, err
	}
	s := &sshStream{fakeStream: <-c.opened, sent: make(chan []byte, 256)}
	c.streams <- s
	return s, nil
}

// relayEnv is a pipeline env behind the relay input, wired as serve does.
type relayEnv struct {
	*pipeEnv
	ctl       relayControl
	tc        *tunnelClient // dispatches the open_stream of the server
	front     *sshFront
	key, host gossh.Signer
	stopFront context.CancelFunc // no new connections, as at the start of a drain
}

func newRelayEnv(t *testing.T, e *pipeEnv) *relayEnv {
	t.Helper()
	ctl := relayControl{&fakeWebControl{user: e.f.user, tickets: map[uuid.UUID]WebTicket{}, opened: make(chan *fakeStream, 64)}, make(chan *sshStream, 64)}
	r := &relayEnv{pipeEnv: e, ctl: ctl, key: newKey(t), host: newKey(t)}
	r.front = newSSHFront(Config{}, r.host, e.p.log)
	r.front.window = newTestBudget(sshWindow.limit) // the one of the process belongs to no synctest bubble
	wf := newWebFront(ctl, e.p.log)
	r.tc = &tunnelClient{log: e.p.log, onOpenStream: wf.enqueue}
	go func() { _ = wf.Serve(e.p.stop, e.p) }()
	r.stopFront = r.serve(t, wf.relay)
	return r
}

// serve runs the SSH front on ln until the test ends or stop is called.
func (r *relayEnv) serve(t *testing.T, ln net.Listener) (stop context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = r.front.Serve(ctx, ln, r.p) })
	t.Cleanup(func() {
		cancel()
		r.p.stopNow()
		wg.Wait()
		require.True(t, waitFor(r.p.active.idle(), 10*time.Second), "sessions still open after the front stopped")
	})
	return cancel
}

// announce delivers an open_stream to the gateway.
func (r *relayEnv) announce(ticket uuid.UUID, kind gatewayv1.OpenStreamKind, clientIP string) {
	r.tc.dispatch(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_OpenStream{
		OpenStream: &gatewayv1.OpenStream{TicketId: ticket.String(), Kind: kind, ClientIp: clientIP}}})
}

// relay opens a relayed stream for the client at clientIP.
func (r *relayEnv) relay(t *testing.T, clientIP string) *sshStream {
	t.Helper()
	r.announce(uuid.New(), gatewayv1.OpenStreamKind_OPEN_STREAM_KIND_RELAY, clientIP)
	select {
	case s := <-r.ctl.streams:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("no relayed stream opened")
		return nil
	}
}

// login logs in as user over s; auth is the env's key by default.
func (r *relayEnv) login(t *testing.T, s *sshStream, user string, auth ...gossh.AuthMethod) *gossh.Client {
	t.Helper()
	if len(auth) == 0 {
		auth = []gossh.AuthMethod{gossh.PublicKeys(r.key)}
	}
	conn := relayClient{Conn: newRelayConn(clientEnd{s}, netip.IPv4Unspecified()), s: s}
	cc, chans, reqs, err := gossh.NewClientConn(conn, "relay", &gossh.ClientConfig{User: user, Auth: auth,
		HostKeyCallback: gossh.FixedHostKey(r.host.PublicKey())})
	require.NoError(t, err)
	c := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// Stream records the data the gateway sends on relayed streams.
func (f *fakeTunnel) Stream(_ context.Context, st *connect.BidiStream[gatewayv1.StreamRequest, gatewayv1.StreamResponse]) error {
	for {
		m, err := st.Receive()
		if err != nil {
			return nil //nolint:nilerr // the gateway ended the stream
		}
		f.with(func(f *fakeTunnel) { f.rec.relayed = append(f.rec.relayed, m.GetFrame().GetData()...) })
	}
}
