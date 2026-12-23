package app

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// cuttable is a TCP path to addr that cut drops, as a network does.
func cuttable(t *testing.T, addr string) (string, func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // loopback
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", addr) //nolint:noctx // loopback
			if err != nil {
				_ = c.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, c, up)
			mu.Unlock()
			go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
			go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
		}
	}()
	cut := func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	}
	t.Cleanup(cut)
	return l.Addr().String(), cut
}

// connect runs werbot connect for prod, as a person does, and returns a
// kubectl of the kubeconfig it prints. cut drops its SSH connection.
func (k *kindStack) connect(t *testing.T) (kubectl, func()) {
	t.Helper()
	k.resourceReady(t, "prod")
	gateway, cut := cuttable(t, k.gwSSH)
	home := t.TempDir()
	cmd := exec.Command(k.cli, "connect", "--gateway", gateway, "--login", "alice", "-i", k.addKeyFile(t), //nolint:gosec,noctx // the binary built above
		"--known-hosts", filepath.Join(home, "known_hosts"), freePort(t)+":prod")
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home}
	var out, errOut syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { // it ends its sessions and removes the kubeconfig
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			t.Error("werbot connect does not stop")
		}
	})
	require.Eventually(t, func() bool { return kubeconfigLine.MatchString(out.String()) }, settle, 20*time.Millisecond, "stderr %q", &errOut)
	return kubectl{kubectlBin: k.kubectls[len(k.kubectls)-1], config: kubeconfigLine.FindStringSubmatch(out.String())[1], home: home,
		websocket: true}, cut
}

// now is the time of the database, for the sessions started after it.
func (k *kindStack) now(t *testing.T) (at time.Time) {
	t.Helper()
	require.NoError(t, k.pool.QueryRow(t.Context(), "SELECT now()").Scan(&at))
	return at
}

// endRoots ends the sessions of prod started since at that are no child, waits
// for them and their children and returns them.
func (k *kindStack) endRoots(t *testing.T, at time.Time) (ids []uuid.UUID) {
	t.Helper()
	rows, err := k.pool.Query(t.Context(), "SELECT id, ended_at IS NULL FROM session WHERE resource_id = $1 AND parent_id IS NULL AND started_at >= $2", k.prod, at)
	require.NoError(t, err)
	var open []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var running bool
		require.NoError(t, rows.Scan(&id, &running))
		if ids = append(ids, id); running {
			open = append(open, id)
		}
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, ids)
	for _, id := range open {
		_ = k.terminate(t, id, "done") // it may have ended meanwhile
	}
	require.Eventually(t, func() bool {
		return k.count(t, "SELECT count(*) FROM session WHERE resource_id = $1 AND ended_at IS NULL AND started_at >= $2", k.prod, at) == 0
	}, settle, 50*time.Millisecond)
	return ids
}
