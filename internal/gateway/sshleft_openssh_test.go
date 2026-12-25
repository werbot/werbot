package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// openSSH returns ssh with the arguments of alice on "flood", whose commands share
// one connection.
func (e *sshEnv) openSSH(t *testing.T) func(args ...string) *exec.Cmd {
	t.Helper()
	bin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh is not in PATH")
	}
	dir, err := os.MkdirTemp("/tmp", "werbot") //nolint:usetesting // the path of a unix socket is short
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	key := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(key, pem.EncodeToMemory(block), 0o600))
	sshPub, err := gossh.NewPublicKey(pub)
	require.NoError(t, err)
	e.f.with(func(f *fakeControl) {
		f.byKey[gossh.FingerprintSHA256(sshPub)] = User{ID: e.m["u1"], Login: "alice"}
	})
	host, port, err := net.SplitHostPort(e.addr)
	require.NoError(t, err)
	socket := filepath.Join(dir, "socket")
	command := func(args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), bin, append([]string{"-F", "/dev/null", "-i", key, "-p", port, "-l", "alice+flood", //nolint:gosec // temp files and a loopback gateway
			"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR",
			"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "ControlPath=" + socket, host}, args...)...)
	}
	master := command("-M", "-N")
	require.NoError(t, master.Start())
	t.Cleanup(func() { _ = master.Process.Kill(); _ = master.Wait() })
	require.Eventually(t, func() bool { _, err := os.Stat(socket); return err == nil }, 10*time.Second, 10*time.Millisecond, "no connection")
	return command
}

// OpenSSH answers the close of a channel only once its output is taken. The end of a
// session behind a paused pager takes nothing from a command on the same connection:
// that one ends later, the last one, with all of its output and its exit status.
func TestOpenSSHKeepsExitStatus(t *testing.T) {
	for _, reason := range []string{"idle_timeout", "terminated"} {
		t.Run(reason, func(t *testing.T) {
			const grace = 2 * time.Second // ssh reports the status and exits in it
			withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec}, serve: flood})
			e := serveFlood(t, Config{}, "flood", sshPolicies, grace)
			ssh := e.openSSH(t)

			cmd := ssh("long")
			out, err := cmd.StdoutPipe()
			require.NoError(t, err)
			e.opened(t, func() { require.NoError(t, cmd.Start()) })

			paused := ssh("run")
			_, err = paused.StderrPipe() // unread
			require.NoError(t, err)
			id := e.opened(t, func() { require.NoError(t, paused.Start()) })
			e.requireFull(t, id)
			e.p.active.Terminate(id, reason)
			require.Eventually(t, func() bool { return e.p.active.used() == 1 }, 5*grace, 5*time.Millisecond, "the slot is taken")

			n, err := io.Copy(io.Discard, out)
			require.NoError(t, err)
			assert.EqualValues(t, longOutput, n)
			_ = cmd.Wait() // its status is checked below
			assert.Equal(t, 7, cmd.ProcessState.ExitCode())
			assert.NotContains(t, e.log.String(), stuckLine)
		})
	}
}
