package sftpproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// fakeGuard records the ops it is asked about and the lines it logs;
// decide nil allows with policy "p1". Version is version.
type fakeGuard struct {
	mu      sync.Mutex
	ops     []Op
	entries []dbproxy.Entry
	decide  func(context.Context, Op) (dbproxy.Verdict, error)
	version string
}

func (g *fakeGuard) Check(ctx context.Context, op Op) (dbproxy.Verdict, error) {
	g.mu.Lock()
	g.ops = append(g.ops, op)
	decide := g.decide
	g.mu.Unlock()
	if decide == nil {
		return dbproxy.Verdict{Allow: true, PolicyIDs: []string{"p1"}}, nil
	}
	return decide(ctx, op)
}

func (g *fakeGuard) Log(e dbproxy.Entry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.entries = append(g.entries, e)
}

func (g *fakeGuard) Version() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.version
}

// publish makes version the snapshot's, deciding with decide from then on.
func (g *fakeGuard) publish(version string, decide func(context.Context, Op) (dbproxy.Verdict, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.version, g.decide = version, decide
}

func (g *fakeGuard) checked() []Op {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.ops)
}

// logged is every line as "<text> <classes> <decision> bytes=<n> sha=<hex> err=<error>".
func (g *fakeGuard) logged() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, e := range g.entries {
		if e.Kind != "file" {
			out = append(out, "kind "+e.Kind)
		}
		out = append(out, fmt.Sprintf("%s %v %s bytes=%d sha=%s err=%s", e.Text, e.Classes, e.Decision, e.Bytes, e.SHA256, e.Error))
	}
	return out
}

// lines counts the logged lines equal to line.
func (g *fakeGuard) lines(line string) int {
	return len(slices.DeleteFunc(g.logged(), func(l string) bool { return l != line }))
}

// refusedLine is the deny line of an op (text: its name and quoted raw
// paths) with classes the gateway refused itself with msg (Ruling T5-a).
func refusedLine(text, classes, msg string) string {
	return text + " " + classes + " deny bytes=0 sha= err=" + msg
}

// denyIf denies the ops match selects with message msg and policy "deny-1".
func denyIf(match func(Op) bool, msg string) func(context.Context, Op) (dbproxy.Verdict, error) {
	return func(_ context.Context, op Op) (dbproxy.Verdict, error) {
		if match(op) {
			return dbproxy.Verdict{Message: msg, PolicyIDs: []string{"deny-1"}}, nil
		}
		return dbproxy.Verdict{Allow: true}, nil
	}
}

// session is a Proxy between a test client and a target.
type session struct {
	cli    net.Conn // the client's end
	c      *sftptest.Client
	home   string
	g      *fakeGuard
	cancel context.CancelFunc
	done   chan error
	ended  bool
	err    error
}

// newHome is a fresh directory, symlinks resolved (macOS /var is /private/var).
func newHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return home
}

// startProxy runs Proxy between an sftptest client and OpenSSH sftp-server
// started in home.
func startProxy(t *testing.T, g *fakeGuard, home string) *session {
	t.Helper()
	s := run(t, g, sftptest.StartServer(t, sshtest.SFTPServer(t), home), home)
	s.open(t)
	return s
}

// run starts Proxy on target without a client; the test cleanup cancels it.
func run(t *testing.T, g *fakeGuard, target io.ReadWriteCloser, home string) *session {
	t.Helper()
	cli, srv := net.Pipe()
	return runOn(t, g, cli, srv, target, home)
}

// runOn is run with a client connection of the test's own: cli is its end, srv
// the gateway's.
func runOn(t *testing.T, g *fakeGuard, cli net.Conn, srv, target io.ReadWriteCloser, home string) *session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{cli: cli, home: home, g: g, cancel: cancel, done: make(chan error, 1)}
	go func() { s.done <- Proxy(ctx, srv, target, g) }()
	t.Cleanup(func() {
		cancel()
		_ = cli.Close()
		_ = s.wait(t)
	})
	return s
}

func (s *session) open(t *testing.T) {
	t.Helper()
	c, err := sftptest.NewClient(s.cli)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	s.c = c
}

// wait returns Proxy's result; it fails the test after 5 s.
func (s *session) wait(t *testing.T) error {
	t.Helper()
	if !s.ended {
		select {
		case s.err = <-s.done:
		case <-time.After(5 * time.Second):
			t.Fatal("Proxy did not return")
		}
		s.ended = true
	}
	return s.err
}

// end closes the client's end and returns Proxy's result.
func (s *session) end(t *testing.T) error {
	t.Helper()
	_ = s.cli.Close()
	return s.wait(t)
}

func write(t *testing.T, p string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, data, 0o600))
}

// fakeTarget is an in-process target: VERSION version to INIT, then the
// packets answer returns for each request, written in order without
// blocking the reads. It records every request after INIT.
type fakeTarget struct {
	mu   sync.Mutex
	reqs []string
	side net.Conn    // its end of the stream
	out  chan packet // what it sends
}

func (f *fakeTarget) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func startFake(t *testing.T, version uint32, answer func(packet, request) []packet) (net.Conn, *fakeTarget) {
	t.Helper()
	proxySide, side := net.Pipe()
	t.Cleanup(func() { _ = side.Close() })
	out := make(chan packet, 4096)
	f := &fakeTarget{side: side, out: out}
	go func() {
		for p := range out {
			if writePacket(side, p) != nil {
				return
			}
		}
	}()
	go func() {
		defer close(out)
		var buf []byte
		for {
			p, frame, err := readPacket(side, buf)
			buf = frame
			if err != nil {
				return
			}
			if p.typ == typeInit {
				out <- packet{typ: typeVersion, body: u32(version)}
				continue
			}
			r, err := parseRequest(p)
			if err != nil {
				return
			}
			f.mu.Lock()
			f.reqs = append(f.reqs, strings.TrimSpace(fmt.Sprintf("%d %s", p.typ, strings.Join(r.paths, " "))))
			f.mu.Unlock()
			for _, a := range answer(p, r) {
				out <- a
			}
		}
	}()
	return proxySide, f
}

func namePacket(id uint32, name string) packet {
	return packet{typ: typeName, id: id, body: cat(u32(1), str(name), str(name), u32(0))}
}

// fakeFS answers as a target with home /home/u where every path resolves
// lexically and nothing is a link: REALPATH a NAME, LSTAT NO_SUCH_FILE,
// STAT empty attributes, OPEN and OPENDIR a new handle, any other request
// OK.
func fakeFS(p packet, r request) []packet {
	switch p.typ {
	case typeRealpath:
		name := r.paths[0]
		switch {
		case name == ".":
			name = "/home/u"
		case !strings.HasPrefix(name, "/"):
			name = "/home/u/" + name
		}
		return []packet{namePacket(p.id, name)}
	case typeLstat:
		return []packet{statusPacket(p.id, fxNoSuchFile, "No such file")}
	case typeStat:
		return []packet{{typ: typeAttrs, id: p.id, body: u32(0)}}
	case typeOpen, typeOpendir:
		return []packet{{typ: typeHandle, id: p.id, body: str(fmt.Sprint("h", p.id))}}
	}
	return []packet{statusPacket(p.id, fxOK, "Success")}
}
