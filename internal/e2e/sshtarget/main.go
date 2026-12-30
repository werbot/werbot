// Command sshtarget is the SSH target of the Playwright e2e suite and of the
// red-team stand: a password SSH server with an ephemeral host key. Exec
// "echo X" prints "X"; a shell echoes its input, that of the login "deaf-<time>"
// only after this time (deafShell). The secret commands print the
// password the client logged in with: "cat /var/tmp/secret" in one write,
// "cat /var/tmp/secret.split" in two writes 50 ms apart cut in the middle of
// the value, "cat /var/tmp/secret.err" on stderr (masking, stage 16 scenario
// 4). The sftp subsystem runs OpenSSH sftp-server in -sftp-dir (default a new
// temporary folder). It is not part of the werbot binary.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:2022", "listen address")
	password := flag.String("password", "", "accepted password")
	sftpDir := flag.String("sftp-dir", "", "folder the sftp subsystem starts in (default a new temporary folder)")
	flag.Parse()
	if *password == "" {
		log.Fatal("sshtarget: -password is required")
	}
	if *sftpDir == "" {
		dir, err := os.MkdirTemp("", "sshtarget-sftp-")
		if err != nil {
			log.Fatalf("sshtarget: %v", err)
		}
		*sftpDir = dir
	}
	srv, err := newServer(*addr, *password, *sftpDir)
	if err != nil {
		log.Fatalf("sshtarget: %v", err)
	}
	log.Fatal(srv.ListenAndServe())
}

// newServer is the server on addr that accepts password; its sftp subsystem
// starts in sftpDir.
func newServer(addr, password, sftpDir string) (*ssh.Server, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	return &ssh.Server{
		Addr:              addr,
		Handler:           handle,
		HostSigners:       []ssh.Signer{signer},
		SubsystemHandlers: map[string]ssh.SubsystemHandler{"sftp": func(s ssh.Session) { serveSFTP(s, sftpDir) }},
		PasswordHandler: func(ctx ssh.Context, p string) bool {
			ok := subtle.ConstantTimeCompare([]byte(p), []byte(password)) == 1
			if ok {
				ctx.SetValue(passwordKey{}, p) // read by the secret commands
			}
			return ok
		},
	}, nil
}

// passwordKey holds the login password in the session context.
type passwordKey struct{}

// splitPause is the pause between the two writes of the split secret.
const splitPause = 50 * time.Millisecond

func handle(s ssh.Session) {
	if s.RawCommand() == "" {
		if after, ok := strings.CutPrefix(s.User(), "deaf-"); ok {
			deafShell(s, after)
		}
		_, _ = io.Copy(s, s)
		return
	}
	respond(s)
	_ = s.Exit(0)
}

// deafShell prints a tick every 100 ms and reads no input for the time after;
// then it prints "reading now". It turns the bracketed paste of the terminal on.
func deafShell(s ssh.Session, after string) {
	d, err := time.ParseDuration(after)
	if err != nil {
		return
	}
	_, _ = io.WriteString(s, "\x1b[?2004h")
	end := time.After(d)
	for i := 0; ; i++ {
		if _, err := fmt.Fprintf(s, "%s\r\ntick %d\r\n", strings.Repeat(".", 4096), i); err != nil {
			return
		}
		select {
		case <-end:
			_, _ = io.WriteString(s, "reading now\r\n")
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// respond writes the output of the exec: a secret command prints the login
// password, any other command is echoed without a leading "echo ".
func respond(s ssh.Session) {
	pass, _ := s.Context().Value(passwordKey{}).(string)
	switch cmd := s.RawCommand(); cmd {
	case "cat /var/tmp/secret":
		_, _ = io.WriteString(s, pass+"\n")
	case "cat /var/tmp/secret.split":
		half := len(pass) / 2
		_, _ = io.WriteString(s, pass[:half])
		time.Sleep(splitPause)
		_, _ = io.WriteString(s, pass[half:]+"\n")
	case "cat /var/tmp/secret.err":
		_, _ = io.WriteString(s.Stderr(), pass+"\n")
	default:
		_, _ = io.WriteString(s, strings.TrimPrefix(cmd, "echo ")+"\n")
	}
}

// sftpServers are the OpenSSH sftp-server paths: Debian and Ubuntu, RHEL,
// macOS. The e2e targets import no werbot package, so the list is local.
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

// serveSFTP runs OpenSSH sftp-server in dir on the session; it ends with it.
func serveSFTP(s ssh.Session, dir string) {
	bin := sftpServer()
	if bin == "" {
		_, _ = fmt.Fprintln(s.Stderr(), "sshtarget: OpenSSH sftp-server not found")
		_ = s.Exit(1)
		return
	}
	cmd := exec.CommandContext(s.Context(), bin, "-d", dir) //nolint:gosec // a fixed system binary
	cmd.Dir, cmd.Env = dir, []string{"HOME=" + dir}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s.Stderr()
	cmd.WaitDelay = time.Second // a client that keeps stdin open does not hold Wait
	if err := cmd.Run(); err != nil {
		_ = s.Exit(1)
		return
	}
	_ = s.Exit(0)
}
