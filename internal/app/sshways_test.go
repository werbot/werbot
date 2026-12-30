package app

import (
	"fmt"
	"io"
	"net"
	"strings"

	gossh "golang.org/x/crypto/ssh"
)

// sshWays are the ways a client uses an ssh resource; each returns nil once
// the target answered.
var sshWays = map[string]func(c *gossh.Client, echo string) error{
	"exec": func(c *gossh.Client, _ string) error {
		return onSession(c, func(s *gossh.Session) error { return s.Run("echo hi") })
	},
	"shell": func(c *gossh.Client, _ string) error {
		return answers(c, "probe-line\r", "probe-line", func(s *gossh.Session) error {
			if err := s.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				return err
			}
			return s.Shell()
		})
	},
	"sftp": func(c *gossh.Client, _ string) error { // SSH_FXP_INIT, answered by SSH_FXP_VERSION 3
		return answers(c, "\x00\x00\x00\x05\x01\x00\x00\x00\x03", "\x02\x00\x00\x00\x03",
			func(s *gossh.Session) error { return s.RequestSubsystem("sftp") })
	},
	"local forward": func(c *gossh.Client, echo string) error {
		nc, err := c.Dial("tcp", echo)
		if err != nil {
			return err
		}
		defer nc.Close() //nolint:errcheck // test client
		if _, err := nc.Write([]byte("x")); err != nil {
			return err
		}
		_, err = io.ReadFull(nc, make([]byte, 1))
		return err
	},
	"remote forward": func(c *gossh.Client, _ string) error {
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		_ = free.Close()
		ln, err := c.Listen("tcp", free.Addr().String())
		if err != nil {
			return err
		}
		return ln.Close()
	},
}

// answers starts a session, sends in and reads until want.
func answers(c *gossh.Client, in, want string, start func(*gossh.Session) error) error {
	return onSession(c, func(s *gossh.Session) error {
		stdin, err := s.StdinPipe()
		if err != nil {
			return err
		}
		stdout, err := s.StdoutPipe()
		if err != nil {
			return err
		}
		if err := start(s); err != nil {
			return err
		}
		if _, err := io.WriteString(stdin, in); err != nil {
			return err
		}
		var got []byte
		buf := make([]byte, 256)
		for !strings.Contains(string(got), want) {
			n, err := stdout.Read(buf)
			got = append(got, buf[:n]...)
			if n == 0 && err != nil {
				return fmt.Errorf("%w after %q", err, got)
			}
		}
		return nil
	})
}

func onSession(c *gossh.Client, use func(*gossh.Session) error) error {
	s, err := c.NewSession()
	if err != nil {
		return err
	}
	defer s.Close() //nolint:errcheck // test client
	return use(s)
}
