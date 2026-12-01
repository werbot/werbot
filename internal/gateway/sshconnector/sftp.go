package sshconnector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/sftpproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// Refusals the user reads as they are (gateway.ClientError).
const (
	// errNoPolicy refuses an SFTP session the gateway could not check: a
	// Guard without a PDP allows every op (Ruling G11).
	errNoPolicy = gateway.ClientError("sftp: no policy for the session")
	// errNoSubsystem is a target that refused the sftp subsystem.
	errNoSubsystem = gateway.ClientError("sftp subsystem is not available on the target")
)

// pathRulesChanged refuses an approved op whose paths hit other path rules
// than before the approval wait (Ruling G9).
const pathRulesChanged = "path rules changed during the approval; retry"

// serveSFTP relays the SFTP session s to the target's sftp subsystem
// through sftpproxy, each checked op decided by the session's policy.
// Without a PDP, a PathEval or a snapshot it refuses before it connects.
// The stream is neither recorded nor masked: the querylog gets kind file
// lines.
func (c Connector) serveSFTP(ctx context.Context, s *gateway.Session) error {
	h := gateway.HooksFrom(ctx)
	if h.PDP == nil || h.PathEval == nil || h.PDP.Version() == "" {
		return errNoPolicy
	}
	client, closeClient, err := c.dial(ctx, s)
	if err != nil {
		return err
	}
	defer closeClient()
	sess, target, err := openSFTP(client)
	if err != nil {
		return err
	}
	defer sess.Close()
	g := dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: "ssh", Action: "ssh.sftp", Metrics: s.Metrics})
	defer g.Close()
	if err := sftpproxy.Proxy(ctx, clientStream(s.Exec), target, sftpGuard{g, h, s.Exec.Stderr}); err != nil {
		return sessionError(err)
	}
	// x/crypto keeps the exit status of a subsystem to itself (Session.Wait
	// needs a started command): a session that ended cleanly exits 0.
	s.Exec.SetExitStatus(0)
	return nil
}

// sessionErrors are the session errors of Proxy the user reads as they
// are (Ruling T7-c): fixed texts, the version's with the target's number.
var sessionErrors = []error{sftpproxy.ErrPacketTooLarge, sftpproxy.ErrMalformed, sftpproxy.ErrTooManyRequests,
	sftpproxy.ErrUnsupportedVersion, sftpproxy.ErrNoHome, sftpproxy.ErrUnsafeHome}

// sessionError is err of Proxy: one of sessionErrors is for the user
// (Ruling T7-a), any other stays the gateway's.
func sessionError(err error) error {
	if slices.ContainsFunc(sessionErrors, func(e error) bool { return errors.Is(err, e) }) {
		return gateway.ClientError(err.Error())
	}
	return err
}

// openSFTP opens a target session running the sftp subsystem. The stream's
// Close is EOF to the target and closes client (the session's own
// connection): a target that ignores EOF cannot hold the session. The
// target's stderr is discarded: unread, it would use up the channel window.
func openSFTP(client *gossh.Client) (*gossh.Session, io.ReadWriteCloser, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, nil, fmt.Errorf("ssh: open session: %w", err)
	}
	target, err := subsystem(sess, client)
	if err != nil {
		_ = sess.Close()
		return nil, nil, err
	}
	return sess, target, nil
}

func subsystem(sess *gossh.Session, client io.Closer) (io.ReadWriteCloser, error) {
	stdin, err := sess.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := sess.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := sess.RequestSubsystem("sftp"); err != nil {
		return nil, fmt.Errorf("%w: %w", errNoSubsystem, err)
	}
	go func() { _, _ = io.Copy(io.Discard, stderr) }() // ends with the channel
	return stream{stdout, stdin, closeFunc(func() error { _ = stdin.Close(); return client.Close() })}, nil
}

// closeFunc is a func as an io.Closer.
type closeFunc func() error

func (f closeFunc) Close() error { return f() }

// stream joins a reader, a writer and a closer.
type stream struct {
	io.Reader
	io.Writer
	io.Closer
}

// clientStream is the client side of e: Close ends a pending read at once,
// which the front's reader cannot do. The copy of e.Stdin ends with it.
func clientStream(e *gateway.Exec) io.ReadWriteCloser {
	pr, pw := io.Pipe()
	go func() {
		_, err := io.Copy(pw, e.Stdin)
		_ = pw.CloseWithError(err)
	}()
	return stream{pr, e.Stdout, pr}
}

// sftpGuard decides the checked SFTP ops of a session as file ops of
// *dbproxy.Guard (which also writes the querylog), with the path rules of
// the current snapshot; an approval wait is told on notice (stderr).
type sftpGuard struct {
	*dbproxy.Guard
	hooks  gateway.SessionHooks
	notice io.Writer
}

// Check decides op. An op the gateway cannot place (opaque) is outside
// every only rule (Ruling G4). An approval is waited for; denied, timed out
// or unavailable, the op is refused with its stage 18 text; allowed after a
// wait, notice reads "Approved". Once approved, paths hitting other path
// rules than before the wait refuse it (Ruling G9). An error (the client left, the gateway drains) ends the session.
func (g sftpGuard) Check(ctx context.Context, op sftpproxy.Op) (dbproxy.Verdict, error) {
	unresolved := slices.Contains(op.Classes, shellclass.Opaque)
	hits, outside := g.hooks.PathEval(op.Paths, op.Home, unresolved)
	dop := fileOp(op, hits, outside)
	v, err := g.Guard.Check(ctx, dop)
	if err != nil || v.Allow || !slices.Equal(v.Obligations, []string{gateway.ObligationApproval}) {
		return v, err
	}
	waited := false // Approve notifies only of a real wait
	v, err = g.Approve(ctx, dop, v, func(id, url string, d time.Duration) error {
		waited = true
		return gateway.WaitNotice(g.notice, id, url, d)
	})
	switch {
	case errors.Is(err, gateway.ErrNotReady):
		return dbproxy.Refused(v, dbproxy.ApprovalUnavailable), nil
	case err != nil || !v.Allow:
		return v, err
	}
	if waited { // as an exec says once approved (Ruling T7-b)
		_, _ = io.WriteString(g.notice, "Approved\r\n")
	}
	if h, o := g.hooks.PathEval(op.Paths, op.Home, unresolved); !slices.Equal(h, hits) || !slices.Equal(o, outside) {
		return dbproxy.Refused(v, pathRulesChanged), nil
	}
	return v, nil
}

// fileOp is the dbproxy file op of op with the path rules its paths hit
// and fall outside of.
func fileOp(op sftpproxy.Op, hits, outside []string) dbproxy.Op {
	dop := dbproxy.Op{Kind: "file", Text: op.Text(), SFTPOp: op.Name, PathHits: hits, PathOutside: outside}
	for _, c := range op.Classes {
		dop.Classes = append(dop.Classes, string(c))
	}
	for _, p := range op.Paths {
		dop.Paths = append(dop.Paths, p.String())
	}
	return dop
}
