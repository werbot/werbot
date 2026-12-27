package gateway

import (
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

func init() {
	all := []connector.Kind{connector.KindTerminal, connector.KindExec, connector.KindStream, connector.KindDatagram}
	connector.Register(connector.Type{Name: "flood", NewConfig: func() proto.Message { return &emptypb.Empty{} },
		Validate: func(proto.Message) error { return nil }, Actions: []string{"flood.connect", "flood.shell", "flood.remote_forward"},
		Kinds: all, Recorded: all, Endpoint: func(proto.Message) connector.Endpoint {
			return connector.Endpoint{AnyTarget: true, NoHealth: true, RemoteForward: true}
		}})
}

const silentTarget = "10.0.0.5:1" // a stream that sends nothing

// flood sends to the client without end and ends like the real connectors: a
// shell or an exec with its writes, a stream or datagrams once a read and the
// writes ended after the close.
func flood(ctx context.Context, s *Session) error {
	switch {
	case s.RemoteForward != nil:
		return floodForward(ctx, s.RemoteForward)
	case s.Terminal != nil:
		floodWrites(ctx, s.Terminal)
	case s.Exec != nil:
		floodExec(ctx, s.Exec)
	case s.Datagram != nil:
		buf := make([]byte, sshdgram.MaxPayload)
		floodRelay(ctx, s.Datagram, writerFunc(func(p []byte) (int, error) { return len(p), s.Datagram.Send(1, p[:1<<10]) }),
			func() error { _, _, err := s.Datagram.Recv(buf); return err })
	case s.Target == silentTarget:
		floodStream(ctx, s.Stream, io.Discard)
	default:
		floodStream(ctx, s.Stream, s.Stream)
	}
	return nil
}

// floodWrites writes to w until ctx ends or a write fails.
func floodWrites(ctx context.Context, w io.Writer) {
	b := make([]byte, 32<<10)
	for ctx.Err() == nil {
		if _, err := w.Write(b); err != nil {
			return
		}
	}
}

const longOutput = 5 << 20

// floodExec floods the client; the command "wait" sends nothing until the
// session ends, "window" fills the window of the client exactly and then does the same,
// "done" ends at once.
func floodExec(ctx context.Context, e *Exec) {
	switch e.Command {
	case "wait":
		<-ctx.Done()
	case "window":
		_, _ = e.Stdout.Write(make([]byte, windowChannelWindowSize))
		<-ctx.Done()
	case "done":
	case "long": // ends by itself, with more output than a window holds
		_, _ = e.Stdout.Write(make([]byte, longOutput))
		e.SetExitStatus(7)
	case connector.SFTPCommand:
		floodWrites(ctx, e.Stdout)
	default:
		floodWrites(ctx, e.Stderr)
	}
}

// floodForward floods one connection to the forward.
func floodForward(ctx context.Context, rf *RemoteForward) error {
	rf.Ready()
	st, err := rf.Open("127.0.0.1", 40000)
	for err != nil && ctx.Err() == nil { // x/crypto knows the forward only after the answer to it
		st, err = rf.Open("127.0.0.1", 40000)
	}
	if err != nil {
		return err
	}
	floodStream(ctx, st, st)
	return nil
}

// floodStream floods w while it reads st.
func floodStream(ctx context.Context, st io.ReadCloser, w io.Writer) {
	buf := make([]byte, 32<<10)
	floodRelay(ctx, st, w, func() error { _, err := st.Read(buf); return err })
}

// floodRelay floods w and calls read until it fails; the end of ctx closes c.
func floodRelay(ctx context.Context, c io.Closer, w io.Writer, read func() error) {
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { floodWrites(ctx, w) })
	for read() == nil { //nolint:revive // until the client or the close ends it
	}
}

// deafConn is the transport of a client that can stop to read, as a stopped
// process does, or read slowly; its TCP connection lives.
type deafConn struct {
	net.Conn
	deaf  atomic.Bool
	slow  atomic.Bool   // 1 KiB every 2 ms: what is on its way needs far more than stuckGraceTest
	pause atomic.Int64  // slow: wait so much longer before each
	got   atomic.Int64  // bytes read
	awake chan struct{} // closed: a deaf client reads on
	gone  chan struct{}
	once  sync.Once
}

func (c *deafConn) Read(p []byte) (int, error) {
	if c.slow.Load() {
		p = p[:min(len(p), 1<<10)]
		<-time.After(2*time.Millisecond + time.Duration(c.pause.Load()))
	}
	n, err := c.Conn.Read(p)
	c.got.Add(int64(n))
	if c.deaf.Load() {
		select {
		case <-c.awake:
		case <-c.gone:
			return 0, net.ErrClosed
		}
	}
	return n, err
}

// wake lets a deaf client read on.
func (c *deafConn) wake() {
	c.deaf.Store(false)
	close(c.awake)
}

func (c *deafConn) Close() error {
	err := c.Conn.Close() // first: the reader that wakes closes it too, and the second one gets an error
	c.once.Do(func() { close(c.gone) })
	return err
}

// openKinds opens a session of each kind on a client of a resource "flood"; the
// test reads nothing of it.
var openKinds = map[string]func(t *testing.T, c *gossh.Client){
	"shell": func(t *testing.T, c *gossh.Client) { startCommand(t, c, true, "") },
	"exec":  func(t *testing.T, c *gossh.Client) { startCommand(t, c, false, "run") },
	"sftp": func(t *testing.T, c *gossh.Client) {
		ch, _, err := c.OpenChannel("session", nil)
		require.NoError(t, err)
		ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{"sftp"}))
		require.NoError(t, err)
		require.True(t, ok)
	},
	"stream": func(t *testing.T, c *gossh.Client) {
		_, err := c.Dial("tcp", "10.0.0.5:5432")
		require.NoError(t, err)
	},
	"silent stream": func(t *testing.T, c *gossh.Client) {
		_, err := c.Dial("tcp", silentTarget)
		require.NoError(t, err)
	},
	"datagram": func(t *testing.T, c *gossh.Client) {
		_, err := openDatagram(c, "10.0.0.5", 5432)
		require.NoError(t, err)
	},
	"remote forward": func(t *testing.T, c *gossh.Client) {
		ln, err := c.Listen("tcp", "127.0.0.1:8081")
		require.NoError(t, err)
		go func() { _, _ = ln.Accept() }()
	},
	"unanswered forward": func(t *testing.T, c *gossh.Client) { // the channel of its connection is never confirmed
		chans := c.HandleChannelOpen("forwarded-tcpip")
		require.True(t, sendForward(t, c, tcpipForward, "127.0.0.1", 8082))
		<-chans
	},
}

// forwardKinds are the kinds that are remote forwards: one the client did not end
// closes its connection in any case.
var forwardKinds = []string{"remote forward", "unanswered forward"}

// startCommand starts cmd, "" for a shell, and leaves its output unread.
func startCommand(t *testing.T, c *gossh.Client, pty bool, cmd string) {
	t.Helper()
	s, err := c.NewSession()
	require.NoError(t, err)
	_, err = s.StdoutPipe()
	require.NoError(t, err)
	_, err = s.StderrPipe()
	require.NoError(t, err)
	if pty {
		require.NoError(t, s.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
	}
	if cmd == "" {
		require.NoError(t, s.Shell())
	} else {
		require.NoError(t, s.Start(cmd))
	}
}

// stuckGraceTest is stuckGrace in the tests.
const stuckGraceTest = 500 * time.Millisecond

// floodSSH is an SSH front over the resource "flood" of type typ, one on which
// every kind of session floods its client.
func floodSSH(t *testing.T, cfg Config, typ string) *sshEnv {
	t.Helper()
	policies := sshPolicies
	if typ == "ssh" {
		policies = sftpSSHPolicies
		withSSHConnector(t, flood)
	} else {
		withConnector(t, funcConn{typ: typ, kinds: []Kind{KindTerminal, KindExec, KindStream, KindDatagram}, serve: flood})
	}
	return serveFlood(t, cfg, typ, policies, stuckGraceTest)
}

// serveFlood is an SSH front with grace over the resource "flood" of type typ,
// whose connector is there.
func serveFlood(t *testing.T, cfg Config, typ, policies string, grace time.Duration) *sshEnv {
	t.Helper()
	e := newSSHEnv(t, cfg)
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, policies, nil, res{"rflood", "flood", typ}))
	return e.serveBudget(t, cfg, grace, sshWindow)
}

// deafClient is a client of "flood" that stops to read once deaf is set.
func (e *sshEnv) deafClient(t *testing.T) (*gossh.Client, *deafConn) {
	t.Helper()
	nc, err := net.Dial("tcp", e.addr)
	require.NoError(t, err)
	dc := &deafConn{Conn: nc, awake: make(chan struct{}), gone: make(chan struct{})}
	conn, chans, reqs, err := gossh.NewClientConn(dc, e.addr, &gossh.ClientConfig{User: "alice+flood",
		Auth: []gossh.AuthMethod{gossh.PublicKeys(e.keys["alice"])}, HostKeyCallback: gossh.FixedHostKey(e.host.PublicKey())})
	require.NoError(t, err)
	c := gossh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { _ = c.Close() })
	return c, dc
}

// opened is the id of the session that open opens.
func (e *sshEnv) opened(t *testing.T, open func()) uuid.UUID {
	t.Helper()
	before := e.p.active.ids()
	open()
	var id uuid.UUID
	require.Eventually(t, func() bool {
		for _, id = range e.p.active.ids() {
			if !slices.Contains(before, id) {
				return true
			}
		}
		return false
	}, 10*time.Second, 5*time.Millisecond, "no session")
	return id
}

// flooded opens a session of kind on c and returns its id once its writes wait
// for the client.
func (e *sshEnv) flooded(t *testing.T, c *gossh.Client, kind string) uuid.UUID {
	t.Helper()
	id := e.opened(t, func() { openKinds[kind](t, c) })
	if kind != "silent stream" && kind != "unanswered forward" {
		e.requireFull(t, id)
	}
	return id
}

// requireFull waits until the writes of session id wait for the client.
func (e *sshEnv) requireFull(t *testing.T, id uuid.UUID) {
	t.Helper()
	var last int64
	require.Eventually(t, func() bool {
		n := e.p.active.countersOf(id).load()[1]
		full := n > 1<<20 && n == last
		last = n
		return full
	}, 10*time.Second, 20*time.Millisecond, "the writes never waited")
}
