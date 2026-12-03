package sftptest

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// Server is an sftp-server process; reads come from its stdout, writes go
// to its stdin.
type Server struct {
	out, in *os.File      // stdout read end, stdin write end
	Exited  chan struct{} // closed when the process has exited
}

// StartServer runs the OpenSSH sftp-server at bin with -d home. Close ends
// its stdin (the process exits) and the read end; the test cleanup kills a
// process still running a second later.
func StartServer(t testing.TB, bin, home string) *Server {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-d", home) //nolint:gosec // a test binary
	cmd.Stdin, cmd.Stdout, cmd.Env = inR, outW, []string{"HOME=" + home}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = inR.Close()
	_ = outW.Close()
	s := &Server{out: outR, in: inW, Exited: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(s.Exited) }()
	t.Cleanup(func() {
		_ = s.Close()
		select {
		case <-s.Exited:
		case <-time.After(time.Second):
			_ = cmd.Process.Kill()
			<-s.Exited
		}
	})
	return s
}

// Read reads the process's stdout.
func (s *Server) Read(p []byte) (int, error) { return s.out.Read(p) }

// Write writes to the process's stdin.
func (s *Server) Write(p []byte) (int, error) { return s.in.Write(p) }

// Close closes stdin and the read end of stdout.
func (s *Server) Close() error {
	_ = s.in.Close()
	return s.out.Close()
}
