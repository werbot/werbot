package gateway

import (
	"testing"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
)

func TestIsFileTransfer(t *testing.T) {
	for _, c := range []string{"scp -t /tmp", "/usr/bin/scp -f x", "rsync --server -e.LsfxC . /x", "/usr/lib/openssh/sftp-server", connector.SFTPCommand} {
		assert.True(t, IsFileTransfer(c), c)
	}
	for _, c := range []string{"ls", "scpx", "", "echo scp"} {
		assert.False(t, IsFileTransfer(c), c)
	}
}

// restrict refuses by the kind of the request: datagrams and remote
// forwards always, streams unless the type records queries.
func TestRestrictKinds(t *testing.T) {
	querylog := connector.Type{RecordFormat: connector.RecordQuerylog}
	terminal := connector.Type{RecordFormat: connector.RecordAsciicast}
	for _, c := range []struct {
		r    OpenRequest
		typ  connector.Type
		want error
	}{
		{OpenRequest{Kind: KindTerminal}, terminal, nil},
		{OpenRequest{Kind: KindExec, Command: "ls"}, terminal, nil},
		{OpenRequest{Kind: KindStream}, querylog, nil},
		{OpenRequest{Kind: KindExec, Command: connector.SFTPCommand}, terminal, errNoFileTransfer},
		{OpenRequest{Kind: KindTerminal, Command: "scp -f x"}, terminal, errNoFileTransfer},
		{OpenRequest{Kind: KindStream}, terminal, errNoPortForward},
		{OpenRequest{Kind: KindStream, RemoteForward: true}, querylog, errNoPortForward},
		{OpenRequest{Kind: KindDatagram}, querylog, errNoPortForward},
	} {
		assert.Equal(t, c.want, restrict(c.r, c.typ, RestrictAll), "%+v", c.r)
		assert.NoError(t, restrict(c.r, c.typ, Restrictions{}), "without restrictions")
	}
	assert.ErrorIs(t, errNoPortForward, ErrRestricted)
	assert.ErrorIs(t, errNoPortForward, ErrDenied)
}

// newGatedSSHEnv is an SSH front whose sessions g gates, with an "ssh"
// connector (sftpSpy) and the resources srv (ssh), db (fake), tcp
// (streamonly), q (querylogger) and denied (forbidden).
func newGatedSSHEnv(t *testing.T, g *testGate) *sshEnv {
	t.Helper()
	withSSHConnector(t, sftpSpy)
	e := newSSHEnvWith(t, Config{}, func(p *Pipeline) {
		p.cfg.Runtime = NewRuntime(p.cfg.Metrics, p.log)
		p.cfg.Runtime.AddGate(g.gate())
	})
	e.m["rsrv"], e.m["rq"] = uuid.New(), uuid.New()
	p := compileTest(t, e.m, sftpSSHPolicies, nil, res{"rsrv", "srv", "ssh"}, res{"rdb", "db", "fake"}, res{"rtcp", "tcp", "streamonly"},
		res{"rq", "q", "querylogger"}, res{"rdenied", "denied", "fake"})
	e.f.with(func(f *fakeControl) { f.policy = p })
	return e
}

// requireDenials checks that the next heartbeat of p reports reasons and
// passes the wire rules.
func requireDenials(t *testing.T, p *Pipeline, reasons ...string) {
	t.Helper()
	hb := p.heartbeat()
	requireValid(t, hb)
	var got []string
	for _, d := range hb.GetDenials() {
		got = append(got, d.GetReason())
	}
	require.Equal(t, reasons, got)
}

// TestRestrictedChannelsRefused: in a gated session, file transfer and
// port forwarding are refused before the server starts it, as restricted
// denials; a policy refusal keeps its own reason; an ungated session and a
// querylog stream pass.
func TestRestrictedChannelsRefused(t *testing.T) {
	g := &testGate{on: "*", admit: startFollow}
	e := newGatedSSHEnv(t, g)
	c := e.client(t, "alice+db")

	out, code := sshExec(t, c, "ls")
	require.Zero(t, code, "positive control: a gated exec that moves no file: %s", out)
	var starts int
	e.f.with(func(f *fakeControl) { starts = f.startCalls })
	out, code = sshExec(t, c, "scp -t /tmp")
	assert.Equal(t, []any{"file transfer is not allowed in this session\r\n", 1}, []any{out, code})

	_, stderr, code := sftpSubsystem(t, e.client(t, "alice+srv"))
	assert.Equal(t, []any{"file transfer is not allowed in this session\r\n", 1}, []any{stderr, code}, "the sftp subsystem")

	_, err := e.client(t, "alice+tcp").Dial("tcp", "10.0.0.1:80")
	var oce *gossh.OpenChannelError
	require.ErrorAs(t, err, &oce)
	assert.Equal(t, []any{gossh.Prohibited, "port forwarding is not allowed in this session"}, []any{oce.Reason, oce.Message})
	e.f.with(func(f *fakeControl) { assert.Equal(t, starts, f.startCalls, "no refused channel started a session") })
	requireDenials(t, e.p, "restricted", "restricted", "restricted")

	out, code = sshExec(t, e.client(t, "alice+denied"), "scp -t /tmp")
	assert.Equal(t, []any{"Access denied\r\n", 1}, []any{out, code})
	requireDenials(t, e.p, "denied")

	conn, err := e.client(t, "alice+q").Dial("tcp", "10.0.0.1:5432")
	require.NoError(t, err, "a stream whose queries are recorded")
	_ = conn.Close()

	pe, _ := newGateEnv(t, &testGate{on: "*", admit: startFollow})
	r := pe.req("fake", KindTerminal)
	r.Command = "scp -f x"
	_, err = pe.p.Open(t.Context(), r)
	require.ErrorIs(t, err, errNoFileTransfer, "a terminal running a file transfer")
	pe.f.setPolicy(fwdPolicy(t, pe.m, "v9", pipePolicies, true))
	_, err = pe.p.Open(t.Context(), pe.fwdReq("fwd", "localhost", 8080))
	require.ErrorIs(t, err, errNoPortForward, "a remote forward")
}

// TestGateDeniedReasonsValid: the denial of a restricted channel and the
// end of a session a gate refused pass the wire rules.
func TestGateDeniedReasonsValid(t *testing.T) {
	e, _ := newGateEnv(t, &testGate{on: "streamonly", admit: startFollow})
	r := e.req("streamonly", KindStream)
	r.Target = "10.0.0.1:80"
	_, err := e.p.Open(t.Context(), r)
	require.ErrorIs(t, err, ErrRestricted)
	requireDenials(t, e.p, "restricted")
	require.NoError(t, protovalidate.Validate(&gatewayv1.EndSessionRequest{SessionId: uuid.NewString(), Reason: endGateDenied}))
}
