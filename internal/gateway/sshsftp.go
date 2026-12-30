package gateway

import (
	"sync/atomic"

	"github.com/gliderlabs/ssh"

	"github.com/werbot/werbot/internal/connector"
	connssh "github.com/werbot/werbot/internal/connector/ssh"
)

// sftpAction is the action the SSH front asks for an sftp subsystem: the
// sftp action of the ssh type. Open refuses it on a resource type without it.
func sftpAction() string {
	typ, _ := connector.Lookup(connssh.TypeName)
	a, _ := typ.SFTPAction()
	return a
}

// sftp serves the sftp subsystem as an exec of connector.SFTPCommand on
// ssh.sftp. gliderlabs accepted the request before the handler runs, so a
// refusal is a text on stderr and exit status 1: stdout is the protocol.
// A drain waits for the exit status.
func (h *sshHandler) sftp(s ssh.Session) {
	defer recoverConn(s.Context(), nil)
	defer h.p.active.front()()
	exitWith(s, h.serveSFTP(s))
}

// serveSFTP opens and runs the SFTP session of s like an exec without a PTY
// and returns its exit status, -1 when the gateway ended it.
func (h *sshHandler) serveSFTP(s ssh.Session) int {
	sctx, notice := s.Context(), &oneWriter{w: s.Stderr()} // Run may still write to it when it returns
	if handshakeUser(sctx) == nil {
		say(notice, openText(h.p.reject(ErrNotReady), "", "", nil))
		return 1
	}
	_, resource, _ := ParseLogin(s.User()) // checked at the handshake
	if resource == "" {
		say(notice, usageText)
		return 1
	}
	r := h.request(sctx, resource, KindExec, Window{}, "")
	r.Command, r.Action, r.Notice, r.ToolCall = connector.SFTPCommand, sftpAction(), notice, toolCallOf(s.Environ())
	r.MFA.Prompt, r.MFA.Notice = noticePrompt(notice), true
	stop := keepalive(sctx, h.keepalive)
	sess, done, err := h.open(sctx, clientOf(sctx), r)
	stop()
	if err != nil {
		say(notice, openText(err, resource, "sftp", h.p.ctl.Policy()))
		return 1
	}
	defer done()
	defer h.p.abort(sess) // nothing once Run ended it
	holdSlot(sctx)
	c, ok := LookupConnector(sess.Resource.Type)
	if !ok { // Open found it; registrations are never removed
		say(notice, openText(ErrUnsupportedType, resource, "sftp", h.p.ctl.Policy()))
		return 1
	}
	var exit atomic.Int32
	sess.Exec = &Exec{Command: sess.Command, Stdin: s, Stdout: s, Stderr: notice,
		SetExitStatus: func(code int) { exit.Store(int32(code)) }} //nolint:gosec // SSH exit statuses fit in 32 bits
	if err := h.run(sctx, clientOf(sctx), sess, c); err != nil {
		say(notice, runText(err, resource))
		return 1
	}
	return exitStatus(sess, exit.Load())
}
