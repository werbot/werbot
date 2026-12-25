package gateway

import (
	"bytes"
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

// sftpBaseline is the stage 23b agent baseline: a snapshot that holds it comes
// from a server that knows ssh.sftp.
const sftpBaseline = `
@id("agent:baseline:sftp")
forbid (principal is Werbot::Agent, action in [Werbot::Action::"ssh.sftp"], resource);`

// sftpBinding binds u1 to everything.
const sftpBinding = `
@id("binding:b")
permit (principal == Werbot::User::"u1", action, resource);`

// sftpOpaqueRule refuses every ssh.sftp request classified opaque, as a
// command rule on [opaque] does.
const sftpOpaqueRule = `
@id("command:o")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource) when { context.classes.contains("opaque") };`

// withSSHConnector registers a gateway connector for "ssh" until the test
// ends: the other gateway tests rely on "ssh" having none (exec_test.go).
func withSSHConnector(t *testing.T, serve func(context.Context, *Session) error) {
	t.Helper()
	withConnector(t, funcConn{typ: "ssh", kinds: []Kind{KindTerminal, KindExec, KindStream}, serve: serve})
}

// withConnector registers c until the test ends.
func withConnector(t *testing.T, c Connector) {
	t.Helper()
	RegisterConnector(c)
	t.Cleanup(func() {
		connMu.Lock()
		defer connMu.Unlock()
		delete(connRegs, c.Type())
	})
}

// sftpPolicy compiles policies of version v over "srv" (ssh) and "fake".
func sftpPolicy(t *testing.T, m ids, v, policies string) *Policy {
	t.Helper()
	return compileV(t, m, v, policies, res{"rsrv", "srv", "ssh"}, res{"rfake", "fake", "fake"})
}

// newSFTPEnv is a pipeline env with an "ssh" connector on policies.
func newSFTPEnv(t *testing.T, policies string) *pipeEnv {
	t.Helper()
	withSSHConnector(t, block)
	e := newPipeEnv(t, 10)
	e.m["rsrv"] = uuid.New()
	e.f.setPolicy(sftpPolicy(t, e.m, "v1", policies))
	return e
}

// sftpReq is the Open request of the SSH front's sftp subsystem on resource.
func (e *pipeEnv) sftpReq(resource string) OpenRequest {
	r := e.cmdReq(resource, KindExec, connector.SFTPCommand)
	r.Action = "ssh.sftp"
	return r
}

// An sftp subsystem opens an exec session running internal:sftp on ssh.sftp,
// recorded as querylog, with nothing classified.
func TestSFTPOpenSession(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline)
	formats := make(chan string, 1)
	e.p.cfg.Recording = func(_ uuid.UUID, _, _ int, format string) RecordingSink {
		formats <- format
		return nopSink{}
	}
	s, err := e.p.Open(t.Context(), e.sftpReq("srv"))
	require.NoError(t, err)
	defer e.p.abort(s)
	require.Equal(t, KindExec, s.Kind)
	require.Equal(t, connector.SFTPCommand, s.Command)
	require.Nil(t, s.Classes)
	require.Equal(t, e.m["u1"].String()+" "+e.m["rsrv"].String()+" 192.0.2.7"+startCmd(connector.SFTPCommand, nil), e.lastStart())
	require.Equal(t, connector.RecordQuerylog, <-formats)
	require.Equal(t, "ssh.sftp", e.trackedReq(s.ID).Action, "the sweeper re-decides ssh.sftp")
}

// Ruling G2: the open step never classifies internal:sftp, so a command rule
// on [opaque] does not refuse it; StartSession gets no classes.
func TestSFTPOpenNoAnalysis(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline+sftpOpaqueRule)
	s, err := e.p.Open(t.Context(), e.sftpReq("srv"))
	require.NoError(t, err)
	defer e.p.abort(s)
	require.Equal(t, e.m["u1"].String()+" "+e.m["rsrv"].String()+" 192.0.2.7"+startCmd(connector.SFTPCommand, nil), e.lastStart())
	require.Empty(t, e.trackedReq(s.ID).Classes)
}

// An approval obligation on ssh.sftp waits on the notice like an exec; the
// recheck after the approval does not classify internal:sftp either.
func TestSFTPOpenApproval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newSFTPEnv(t, sftpBinding+sftpBaseline+sftpOpaqueRule+`
@id("command:w")
@obligation("approval")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource) unless { context.approval_granted };`)
		a := &fakeApprovals{ttl: 5 * time.Minute, statuses: []string{"pending"}}
		e.f.with(func(f *fakeControl) { f.approvals = a })
		time.AfterFunc(10*time.Second, func() { a.decide("approved") })
		var notice bytes.Buffer
		r := e.sftpReq("srv")
		r.Notice = &notice
		s, err := e.p.Open(t.Context(), r)
		require.NoError(t, err)
		e.p.abort(s)
		require.Equal(t, "Waiting for approval a1, timeout 5m\r\nhttps://werbot.test/requests/a1\r\nApproved\r\n", notice.String())
		require.Equal(t, []approvalRequest{{UserID: e.m["u1"], ResourceID: e.m["rsrv"], Command: connector.SFTPCommand,
			Reasons: []string{"command:w"}}}, a.requests)
		require.Equal(t, 1, e.startCalls())
	})
}

// Ruling G8: a snapshot without agent:baseline:sftp comes from a server that
// does not know ssh.sftp: its rules never cover it, so SFTP is refused.
func TestSFTPRequiresServerSupport(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding)
	_, err := e.p.Open(t.Context(), e.sftpReq("srv"))
	require.ErrorIs(t, err, ErrUnsupportedKind)
	require.Equal(t, "Resource srv does not support sftp sessions", openText(err, "srv", "sftp", nil))
	require.Zero(t, e.startCalls())
	require.Contains(t, e.log.String(), "sftp: the server's policy does not know ssh.sftp; upgrade the server")
}

// A type without an sftp action has no sftp sessions.
func TestSFTPUnsupportedTypeOpen(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline)
	_, err := e.p.Open(t.Context(), e.sftpReq("fake"))
	require.ErrorIs(t, err, ErrUnsupportedKind)
	require.Zero(t, e.startCalls())
}

// Ruling G17: internal:sftp runs only as the type's sftp action of an exec,
// and an action runs only as that; anything else is refused before the session.
func TestReservedCommandOpen(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline)
	for name, r := range map[string]OpenRequest{
		"exec without action":     e.cmdReq("srv", KindExec, connector.SFTPCommand),
		"terminal without action": e.cmdReq("srv", KindTerminal, connector.SFTPCommand),
		"terminal with action":    func() OpenRequest { r := e.sftpReq("srv"); r.Kind = KindTerminal; return r }(),
		"exec action":             func() OpenRequest { r := e.sftpReq("srv"); r.Action = "ssh.exec"; return r }(),
		"other command":           func() OpenRequest { r := e.sftpReq("srv"); r.Command = "ls"; return r }(),
		"another type's action":   func() OpenRequest { r := e.sftpReq("srv"); r.Action = "fake.sftp"; return r }(),
	} {
		_, err := e.p.Open(t.Context(), r)
		require.ErrorIs(t, err, ErrDenied, name)
		require.Equal(t, "Access denied", openText(err, "srv", r.Kind, nil), name)
	}
	require.Zero(t, e.startCalls())
	ds := e.p.denials.take()
	require.NotEmpty(t, ds)
	require.Equal(t, "denied", ds[0].GetReason())
}

// Ruling G3: the querylog lines of an SFTP session count as its queries, though
// the exec wraps its recording.
func TestSFTPQueriesCounted(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline)
	s, err := e.p.Open(t.Context(), e.sftpReq("srv"))
	require.NoError(t, err)
	s.Exec = &Exec{Command: s.Command, Stdin: &bytes.Buffer{}, Stdout: io.Discard, Stderr: io.Discard, SetExitStatus: func(int) {}}
	two := funcConn{typ: "ssh", kinds: []Kind{KindExec}, serve: func(_ context.Context, s *Session) error {
		_ = s.Recording.Event(map[string]string{"kind": "file"})
		_ = s.Recording.Event(map[string]string{"kind": "file"})
		return nil
	}}
	require.NoError(t, e.p.Run(t.Context(), s, two))
	require.Eventually(t, func() bool { return endResult(s.ID) != nil }, 2*time.Second, 5*time.Millisecond)
	require.EqualValues(t, 2, endResult(s.ID).Queries)
}

// The SFTP stream is the protocol: it is never masked, whatever mask_output says.
func TestSFTPNotMaskedInRun(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline)
	e.f.with(func(f *fakeControl) { f.policy.maskOutput = "all" })
	s, err := e.p.Open(t.Context(), e.sftpReq("srv"))
	require.NoError(t, err)
	s.Secret = Secret{Kind: "password", Value: []byte(maskSecret)}
	var out bytes.Buffer
	s.Exec = &Exec{Command: s.Command, Stdin: &bytes.Buffer{}, Stdout: &out, Stderr: io.Discard, SetExitStatus: func(int) {}}
	require.NoError(t, e.p.Run(t.Context(), s, funcConn{typ: "ssh", kinds: []Kind{KindExec}, serve: leak}))
	require.Equal(t, "pw="+maskSecret+"\n", out.String())
}

// The sweeper re-decides an SFTP session on ssh.sftp: a forbid of ssh.sftp
// revokes it, a command rule on [opaque] does not (Ruling G2).
func TestSFTPSessionRevoked(t *testing.T) {
	e := newSFTPEnv(t, sftpBinding+sftpBaseline)
	startSweeper(t, e.p)
	s, err := e.p.Open(t.Context(), e.sftpReq("srv"))
	require.NoError(t, err)
	e.runBlocker(t, s)
	e.f.setPolicy(sftpPolicy(t, e.m, "v2", sftpBinding+sftpBaseline+sftpOpaqueRule))
	e.stillRunning(t, s.ID)
	e.f.setPolicy(sftpPolicy(t, e.m, "v3", sftpBinding+sftpBaseline+`
@id("custom:nosftp")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource);`))
	e.ended(t, s.ID, "access_revoked")
}

// connectOf is the connect request of a session: no operation of an SFTP
// session carries over to it, nor to the base of its hooks.
func TestConnectOfClearsSFTPOp(t *testing.T) {
	req := AccessRequest{Action: "ssh.sftp", Command: "remove /srv/a", Classes: []string{"destructive"},
		Paths: []string{"/srv/a"}, PathHits: []string{"p"}, PathOutside: []string{"p"}, SFTPOp: "remove"}
	require.Equal(t, AccessRequest{}, connectOf(req))
}
