package sshtest

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
)

// sftpServers are the OpenSSH sftp-server paths: Debian and Ubuntu, RHEL,
// macOS.
var sftpServers = []string{"/usr/lib/openssh/sftp-server", "/usr/libexec/openssh/sftp-server", "/usr/libexec/sftp-server"}

// sftpServer is the first OpenSSH sftp-server found, or "".
func sftpServer() string {
	for _, p := range sftpServers {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// SFTPServer returns the path of OpenSSH sftp-server. Without one the test
// is skipped, or fails when CI=true (CI installs it).
func SFTPServer(t testing.TB) string {
	t.Helper()
	p := sftpServer()
	switch {
	case p != "":
		return p
	case os.Getenv("CI") == "true":
		t.Fatal("sshtest: OpenSSH sftp-server not found")
	default:
		t.Skip("sshtest: OpenSSH sftp-server not found")
	}
	return ""
}

// SFTP makes the target serve the sftp subsystem with OpenSSH sftp-server
// started in home (-d home); the process ends with the session. A test
// calls SFTPServer first, to skip when the binary is missing.
func SFTP(home string) Option {
	return func(tg *Target) { tg.sftp = func(s ssh.Session) { sftpSubsystem(home, s) } }
}

func sftpSubsystem(home string, s ssh.Session) {
	bin := sftpServer()
	if bin == "" {
		_, _ = fmt.Fprintln(s.Stderr(), "sshtest: OpenSSH sftp-server not found")
		_ = s.Exit(1)
		return
	}
	cmd := exec.CommandContext(s.Context(), bin, "-d", home) //nolint:gosec // a fixed test binary
	cmd.Dir, cmd.Env = home, []string{"HOME=" + home}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s.Stderr()
	cmd.WaitDelay = time.Second // a client that keeps stdin open does not hold Wait
	if err := cmd.Run(); err != nil {
		_ = s.Exit(1)
		return
	}
	_ = s.Exit(0)
}
