package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/connector"
)

// sftpSpy prints the exec the connector got and exits 3.
func sftpSpy(_ context.Context, s *Session) error {
	_, _ = fmt.Fprintf(s.Exec.Stdout, "kind=%s cmd=%s", s.Kind, s.Exec.Command)
	s.Exec.SetExitStatus(3)
	return nil
}

// newSFTPSSHEnv is an SSH front with an "ssh" connector (sftpSpy) on
// policies over "srv" (ssh) and "db" (fake).
func newSFTPSSHEnv(t *testing.T, agent bool, policies string) *sshEnv {
	t.Helper()
	withSSHConnector(t, sftpSpy) // first: removed after the front stopped
	var e *sshEnv
	if agent {
		e = newAgentSSHEnv(t)
	} else {
		e = newSSHEnv(t, Config{})
	}
	e.m["rsrv"] = uuid.New()
	e.sftpPolicy(t, policies)
	return e
}

// sftpPolicy sets policies over "srv" (ssh) and "db" (fake).
func (e *sshEnv) sftpPolicy(t *testing.T, policies string) {
	t.Helper()
	p := compileTest(t, e.m, policies, nil, res{"rsrv", "srv", "ssh"}, res{"rdb", "db", "fake"})
	e.f.with(func(f *fakeControl) { f.policy = p })
}

// sftpSSHPolicies permit everything; the snapshot is a 23b server's.
const sftpSSHPolicies = sshPolicies + sftpBaseline

// sftpSubsystem requests the sftp subsystem on a new session channel of c;
// it returns stdout, stderr and the exit status (-1: none). x/crypto's
// Session waits only for a command it started, so the channel is driven directly.
func sftpSubsystem(t *testing.T, c *gossh.Client) (stdout, stderr string, code int) {
	t.Helper()
	ch, reqs, err := c.OpenChannel("session", nil)
	require.NoError(t, err)
	defer ch.Close() //nolint:errcheck // already closed by the server
	status := make(chan int, 1)
	go func() {
		code := -1
		for r := range reqs {
			if r.Type == "exit-status" && len(r.Payload) == 4 {
				code = int(binary.BigEndian.Uint32(r.Payload))
			}
		}
		status <- code
	}()
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{"sftp"}))
	require.NoError(t, err)
	require.True(t, ok, "the subsystem request is accepted")
	var errOut bytes.Buffer
	copied := make(chan error, 1)
	go func() { _, err := io.Copy(&errOut, ch.Stderr()); copied <- err }()
	out, err := io.ReadAll(ch)
	require.NoError(t, err)
	require.NoError(t, <-copied)
	return string(out), errOut.String(), <-status
}

// The sftp subsystem runs an exec of internal:sftp on the resource's connector;
// stdout is the connector's, the exit status its own.
func TestSFTPSubsystemOpens(t *testing.T) {
	e := newSFTPSSHEnv(t, false, sftpSSHPolicies)
	out, errOut, code := sftpSubsystem(t, e.client(t, "alice+srv"))
	assert.Equal(t, "kind=exec cmd="+connector.SFTPCommand, out)
	assert.Empty(t, errOut)
	assert.Equal(t, 3, code)
	assert.Equal(t, 1, e.startCalls())
}

// Without ssh.sftp the subsystem is refused on stderr with exit 1; stdout,
// the protocol stream, stays empty.
func TestSFTPSubsystemDenied(t *testing.T) {
	e := newSFTPSSHEnv(t, false, sftpSSHPolicies+`
@id("custom:nosftp")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource);`)
	out, errOut, code := sftpSubsystem(t, e.client(t, "alice+srv"))
	assert.Empty(t, out)
	assert.Equal(t, "Access denied\r\n", errOut)
	assert.Equal(t, 1, code)
	assert.Zero(t, e.startCalls())
	ds := e.p.denials.take()
	require.Len(t, ds, 1)
	assert.Equal(t, connector.SFTPCommand, ds[0].GetTarget())

	e.sftpPolicy(t, sftpSSHPolicies+`
@id("custom:nosftp")
@message("no file transfer")
forbid (principal, action == Werbot::Action::"ssh.sftp", resource);`)
	out, errOut, code = sftpSubsystem(t, e.client(t, "alice+srv"))
	assert.Empty(t, out)
	assert.Equal(t, "Command denied: no file transfer\r\n", errOut)
	assert.Equal(t, 1, code)
}

// An agent never opens SFTP: the baseline forbid outweighs any permit.
func TestSFTPSubsystemAgentDenied(t *testing.T) {
	e := newSFTPSSHEnv(t, true, sftpSSHPolicies)
	out, errOut, code := sftpSubsystem(t, e.client(t, "alice+srv"))
	assert.Empty(t, out)
	assert.Equal(t, "Access denied\r\n", errOut)
	assert.Equal(t, 1, code)
	assert.Zero(t, e.startCalls())
	ds := e.p.denials.take() // the plain fake has no RecordDenial: the heartbeat reports it
	require.Len(t, ds, 1)
	assert.Equal(t, connector.SFTPCommand, ds[0].GetTarget())
	assert.Equal(t, e.m["run1"].String(), ds[0].GetAgentRunId())
}

// A menu login or a gateway that is not ready opens no subsystem; the text
// goes to stderr.
func TestSFTPMenuLogin(t *testing.T) {
	e := newSFTPSSHEnv(t, false, sftpSSHPolicies)
	out, errOut, code := sftpSubsystem(t, e.client(t, "alice"))
	assert.Empty(t, out)
	assert.Equal(t, usageText+"\r\n", errOut)
	assert.Equal(t, 1, code)

	e.f.with(func(f *fakeControl) { f.keyErrs[fp(e.keys["alice"])] = connect.NewError(connect.CodeUnavailable, nil) })
	out, errOut, code = sftpSubsystem(t, e.client(t, "alice+srv"))
	assert.Empty(t, out)
	assert.Equal(t, "Gateway is not ready, try again later\r\n", errOut)
	assert.Equal(t, 1, code)
	assert.Zero(t, e.startCalls())
}

func TestSFTPUnsupportedType(t *testing.T) {
	e := newSFTPSSHEnv(t, false, sftpSSHPolicies)
	out, errOut, code := sftpSubsystem(t, e.client(t, "alice+db"))
	assert.Empty(t, out)
	assert.Equal(t, "Resource db does not support sftp sessions\r\n", errOut)
	assert.Equal(t, 1, code)
	assert.Zero(t, e.startCalls())
}

// gliderlabs refuses a subsystem without a handler at request level.
func TestUnknownSubsystemRejected(t *testing.T) {
	e := newSFTPSSHEnv(t, false, sftpSSHPolicies)
	s, err := e.client(t, "alice+srv").NewSession()
	require.NoError(t, err)
	defer s.Close() //nolint:errcheck // test session
	require.Error(t, s.RequestSubsystem("foo"))
	assert.Zero(t, e.startCalls())
}

// Ruling G17: internal:sftp as a command is refused on every front, so no
// exec stands in for an SFTP session.
func TestReservedCommandRejected(t *testing.T) {
	e := newSFTPSSHEnv(t, false, sftpSSHPolicies)
	out, code := run(t, e.client(t, "alice+srv"), false, connector.SFTPCommand)
	assert.Equal(t, "Access denied\r\n", out)
	assert.Equal(t, 1, code)
	out, code = run(t, e.client(t, "alice+srv"), true, connector.SFTPCommand)
	assert.Equal(t, "Access denied\r\n", out, "a terminal with the command")
	assert.Equal(t, 1, code)
	assert.Zero(t, e.startCalls())

	synctest.Test(t, func(t *testing.T) {
		w, _ := newWebAgentEnv(t)
		// the agent may run anything here: only the reserved command check refuses it
		w.f.setPolicy(webAgentPolicy(t, w.m, `
@id("agent:any")
permit (principal is Werbot::Agent, action, resource);`))
		st := w.open(t, execTicket(connector.SFTPCommand, uuid.Nil))
		assert.Equal(t, "denied", st.closedWith(t))
		assert.Equal(t, execOut{stderr: "Access denied\r\n", codes: []int32{1}}, readExecFrames(t, []byte(st.output())))
		assert.Zero(t, w.startCalls())
	})
}
