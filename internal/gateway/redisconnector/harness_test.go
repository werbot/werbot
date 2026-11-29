package redisconnector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/redcon"
	"google.golang.org/protobuf/encoding/protojson"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// memRecording keeps the querylog lines of the sessions of a gateway.
type memRecording struct {
	mu      sync.Mutex
	entries []dbproxy.Entry
}

func (*memRecording) Output([]byte)               {}
func (*memRecording) Input([]byte)                {}
func (*memRecording) Resize(int, int)             {}
func (*memRecording) Marker(string)               {}
func (*memRecording) Close(context.Context) error { return nil }

func (m *memRecording) Event(v any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, v.(dbproxy.Entry))
	return nil
}

func (m *memRecording) all() []dbproxy.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.entries)
}

// testPDP decides with rule (nil allows) for a profile with query rules.
type testPDP struct {
	rule func(gateway.AccessRequest) gateway.Decision
}

func (p testPDP) Decide(r gateway.AccessRequest) gateway.Decision {
	if p.rule == nil {
		return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
	}
	return p.rule(r)
}

func (testPDP) Version() string { return "v1" }

func (testPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true, TextDependent: true}
}

// gwOpts configure the sessions of a gateway.
type gwOpts struct {
	cfg    func(*redisv1.Config) // edits the resource config (user app, agent_username agent)
	hooks  gateway.SessionHooks
	secret string                                                            // the session's password (default appPass)
	dial   func(ctx context.Context, network, addr string) (net.Conn, error) // the session's dialer (nil: tcp)
}

// gw serves Connector sessions of one resource on a loopback listener.
type gw struct {
	addr string
	rec  *memRecording
	errs chan error // the result of each Serve
}

func tcpDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// configOf is the plaintext config of the database at addr (user app,
// agent_username agent) with edit applied.
func configOf(t testing.TB, addr string, edit func(*redisv1.Config)) []byte {
	t.Helper()
	host, port, _ := net.SplitHostPort(addr)
	p, _ := strconv.Atoi(port)
	cfg := &redisv1.Config{Host: host, Port: uint32(p), TlsMode: "disable", Username: "app", AgentUsername: "agent"} //nolint:gosec // a listener port
	if edit != nil {
		edit(cfg)
	}
	raw, err := protojson.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// startGW serves sessions of a resource on the database at addr.
func startGW(t testing.TB, addr string, o gwOpts) *gw {
	t.Helper()
	g := &gw{rec: &memRecording{}, errs: make(chan error, 64)}
	res := gateway.Resource{ID: uuid.New(), Name: "cache", Type: "redis", Config: configOf(t, addr, o.cfg)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g.addr = ln.Addr().String()
	secret := o.secret
	if secret == "" {
		secret = appPass
	}
	ctx, cancel := context.WithCancel(gateway.WithHooks(context.Background(), o.hooks))
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			s := &gateway.Session{ID: uuid.New(), Resource: res, Stream: nc, Recording: g.rec, Dial: tcpDial,
				Secret: gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(secret)}}
			if o.dial != nil {
				s.Dial = o.dial
			}
			wg.Go(func() {
				select { // a benchmark's sessions outnumber the buffer: their results are dropped
				case g.errs <- Connector{}.Serve(ctx, s):
				default:
				}
			})
		}
	})
	t.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return g
}

// ended is the result of the next Serve to end, within 5 seconds.
func (g *gw) ended(t testing.TB) error {
	t.Helper()
	select {
	case err := <-g.errs:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
		return nil
	}
}

// client is a raw RESP client of a gateway.
type client struct {
	nc  net.Conn
	r   *bufio.Reader
	raw *rawReader
}

func newClient(nc net.Conn) *client {
	raw := &rawReader{r: nc}
	return &client{nc: nc, r: bufio.NewReader(raw), raw: raw}
}

// rawReader keeps every byte read through it; off is how many of them
// the client took as replies.
type rawReader struct {
	r   io.Reader
	buf []byte
	off int
}

func (r *rawReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.buf = append(r.buf, p[:n]...)
	return n, err
}

func (g *gw) client(t testing.TB) *client {
	t.Helper()
	nc, err := net.Dial("tcp", g.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	return newClient(nc)
}

// enc is the RESP array of args.
func enc(args ...string) string {
	b := redcon.AppendArray(nil, len(args))
	for _, a := range args {
		b = redcon.AppendBulkString(b, a)
	}
	return string(b)
}

func (c *client) send(t testing.TB, raw string) {
	t.Helper()
	if _, err := io.WriteString(c.nc, raw); err != nil {
		t.Fatal(err)
	}
}

// read is the next reply, as it came.
func (c *client) read(t testing.TB) string {
	t.Helper()
	_ = c.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	out, err := c.next()
	require.NoError(t, err)
	return out
}

// next frames the next reply with copyReply and returns its bytes as
// they came (copyReply itself rewrites database errors).
func (c *client) next() (string, error) {
	_, n, err := copyReply(bufio.NewWriter(io.Discard), c.r, nil)
	out := string(c.raw.buf[c.raw.off : c.raw.off+int(n)])
	c.raw.off += int(n)
	return out, err
}

// do sends args and reads the reply.
func (c *client) do(t testing.TB, args ...string) string {
	t.Helper()
	c.send(t, enc(args...))
	return c.read(t)
}

// eof requires the gateway to close the connection within 5 seconds.
func (c *client) eof(t testing.TB) {
	t.Helper()
	_ = c.nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := c.next()
	require.True(t, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF), "the gateway closed the connection: %v", err)
}

// close ends the client and waits for its session.
func (c *client) close(t testing.TB, g *gw) error {
	t.Helper()
	_ = c.nc.Close()
	return g.ended(t)
}

// entryOf is the querylog line of text.
func entryOf(t testing.TB, es []dbproxy.Entry, text string) dbproxy.Entry {
	t.Helper()
	for _, e := range es {
		if e.Text == text {
			return e
		}
	}
	t.Fatalf("no querylog line %q in %v", text, es)
	return dbproxy.Entry{}
}

// bulk is the RESP bulk string of s.
func bulk(s string) string { return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n" }
