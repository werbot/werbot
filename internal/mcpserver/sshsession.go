package mcpserver

import (
	"context"
	"io"

	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshca"
)

// session is an SSH session with its output streams.
type session struct {
	*ssh.Session
	stdout, stderr io.Reader
}

// session opens a session for toolCall on c, within openLimit when c is kept.
// No command has started when it fails.
func (p *sshConns) session(ctx context.Context, c *sshConn, kept bool, toolCall string) (*session, error) {
	if kept {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.openLimit)
		defer cancel()
	}
	return within(ctx, func() (*session, error) { return newSession(c.client, toolCall) })
}

// newSession is a session of client with toolCall in WERBOT_TOOL_CALL; with an
// error it is closed by within.
func newSession(client *ssh.Client, toolCall string) (*session, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	s := &session{Session: sess}
	if s.stdout, err = sess.StdoutPipe(); err != nil {
		return s, err
	}
	if s.stderr, err = sess.StderrPipe(); err != nil {
		return s, err
	}
	return s, sess.Setenv(sshca.EnvToolCall, toolCall)
}

// within returns the session of f, or the error of ctx when it ends first: an
// SSH request has no other way out while its connection lives. A session that
// comes with an error or too late is closed.
func within(ctx context.Context, f func() (*session, error)) (*session, error) {
	type result struct {
		s   *session
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := f()
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if r.err != nil && r.s != nil {
			_ = r.s.Close()
		}
		return r.s, r.err
	case <-ctx.Done():
		go func() {
			if r := <-done; r.s != nil {
				_ = r.s.Close()
			}
		}()
		return nil, ctx.Err()
	}
}
