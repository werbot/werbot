//go:build unix

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

const uploadsOnly = "Uploads go to ~/upload only"

// TestE2ESFTPPathRuleDenied: an only folder rule for writes refuses a put
// outside the folder at the target-resolved path: OpenSSH sftp prints
// "Permission denied", an SFTP client reads the rule's message, the target
// gets nothing and the querylog has the deny line; a put inside runs.
func TestE2ESFTPPathRuleDenied(t *testing.T) {
	e := newSFTPEnv(t, false)
	id := e.pathRule(t, "only", "write", uploadsOnly, "~/upload/**")
	e.probeRules(t)
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "f.txt"), []byte("f\n"), 0o600))

	_, stderr, code := e.sftp(t, e.keyFile, "put f.txt docs/f.txt\n")
	assert.NotZero(t, code)
	assert.Contains(t, stderr, "Permission denied")
	assert.NoFileExists(t, filepath.Join(e.home, "docs", "f.txt"))
	deny := lineOf(t, e.fileLog(t, e.sftpSessions(t, 1)[0]), "open "+filepath.Join(e.home, "docs", "f.txt"))
	assert.Equal(t, "deny", deny.Decision)
	assert.Equal(t, uploadsOnly, deny.Error)
	assert.Equal(t, []string{"path:" + id}, deny.PolicyIDs)

	_, stderr, code = e.sftp(t, e.keyFile, "put f.txt upload/f.txt\n")
	require.Zero(t, code, "stderr: %s", stderr)
	assert.FileExists(t, filepath.Join(e.home, "upload", "f.txt"))

	var st *sftptest.StatusError
	err := e.rawSFTP(t).Put("docs/g.txt", []byte("g\n"), 1024)
	require.ErrorAs(t, err, &st)
	assert.Equal(t, &sftptest.StatusError{Code: 3, Msg: uploadsOnly}, st, "the client reads the rule's message")
	assert.NoFileExists(t, filepath.Join(e.home, "docs", "g.txt"))
}

// TestE2ESFTPApproval: a remove under an approval command rule waits for a
// person with the wait notice on the client's stderr, and the target gets
// nothing meanwhile; approved, it runs; denied, the client reads
// "Permission denied" and the file stays.
func TestE2ESFTPApproval(t *testing.T) {
	e := newSFTPEnv(t, false)
	carol := e.addAdmin(t, "carol")
	e.commandRule(t, e.srv, "approval", "", "destructive")
	requestPolicy(t, signIn(t, e.url, "alice@example.com"), "srv-commands", false, e.srv)
	e.probeRules(t)
	upload := filepath.Join(e.home, "upload")
	for _, f := range []string{"x", "y"} {
		require.NoError(t, os.WriteFile(filepath.Join(upload, f), []byte(f), 0o600))
	}
	ctx := context.Background()

	for _, approve := range []bool{true, false} {
		name := map[bool]string{true: "x", false: "y"}[approve]
		cmd, done := e.sftpCmd(t, e.keyFile, "rm upload/"+name+"\n"), make(chan execResult, 1)
		go func() {
			stdout, stderr, code := result(cmd)
			done <- execResult{stdout, stderr, code}
		}()
		id := e.pendingApproval(t, "remove "+filepath.Join(upload, name))
		assert.FileExists(t, filepath.Join(upload, name), "the target gets nothing during the wait")
		var err error
		if approve {
			_, err = carol.req.Approve(ctx, connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
		} else {
			_, err = carol.req.Deny(ctx, connect.NewRequest(&werbotv1.DenyRequest{Id: id}))
		}
		require.NoError(t, err)
		var r execResult
		select {
		case r = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("sftp did not finish within 5s of the decision")
		}
		assert.Contains(t, r.stderr, fmt.Sprintf("Waiting for approval %s, timeout 5m\r\n", id))
		if approve {
			assert.Zero(t, r.code, "stderr: %s", r.stderr)
			assert.Contains(t, r.stderr, "Approved\r\n")
			assert.NoFileExists(t, filepath.Join(upload, name))
			continue
		}
		assert.NotZero(t, r.code)
		assert.Contains(t, r.stderr, "Permission denied")
		assert.NotContains(t, r.stderr, "Approved")
		assert.FileExists(t, filepath.Join(upload, name), "a denied remove never reaches the target")
	}
	ids := e.sftpSessions(t, 2)
	assert.Equal(t, "approval", lineOf(t, e.fileLog(t, ids[0]), "remove "+filepath.Join(upload, "x")).Decision)
	denied := lineOf(t, e.fileLog(t, ids[1]), "remove "+filepath.Join(upload, "y"))
	assert.Equal(t, "deny", denied.Decision)
	assert.Equal(t, "approval denied", denied.Error)
}

// pendingApproval waits up to 10s for the pending approval of the operation
// text and returns its id: the approvers see the target-resolved path.
func (e sftpEnv) pendingApproval(t *testing.T, text string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		return e.pool.QueryRow(context.Background(),
			"SELECT id::text FROM approval WHERE status = 'pending' AND command = $1", text).Scan(&id) == nil
	}, 10*time.Second, 50*time.Millisecond)
	return id
}

// TestE2ESFTPCustomCedarOp: a custom policy on context.sftp_op forbids one
// operation; OpenSSH sftp prints "Permission denied" and the others run.
func TestE2ESFTPCustomCedarOp(t *testing.T) {
	e := newSFTPEnv(t, false)
	e.customPolicy(t, "no-mkdir", `forbid (principal, action == Werbot::Action::"ssh.sftp", resource) when { context.sftp_op == "mkdir" };`)
	e.probeRules(t)
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "f.txt"), []byte("f\n"), 0o600))

	_, stderr, code := e.sftp(t, e.keyFile, "mkdir upload/d\n")
	assert.NotZero(t, code)
	assert.Contains(t, stderr, "Permission denied")
	assert.NoDirExists(t, filepath.Join(e.home, "upload", "d"))
	_, stderr, code = e.sftp(t, e.keyFile, "put f.txt upload/f.txt\n")
	require.Zero(t, code, "stderr: %s", stderr)
	assert.FileExists(t, filepath.Join(e.home, "upload", "f.txt"))
}

// TestE2ESFTPRevokedMidSession: a policy that forbids ssh.sftp ends an open
// SFTP session with access_revoked within 2s and its next operation fails;
// exec on the resource still runs.
func TestE2ESFTPRevokedMidSession(t *testing.T) {
	e := newSFTPEnv(t, false)
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "f.txt"), []byte("f\n"), 0o600))
	cmd := e.openssh(t, "sftp", e.keyFile, "-b", "-", e.dest())
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	var out, errOut syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() }) // reaped even when the test stops early
	_, err = io.WriteString(stdin, "put f.txt upload/f.txt\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(e.home, "upload", "f.txt"))
		return err == nil
	}, 10*time.Second, 50*time.Millisecond, "the session runs")

	called := time.Now()
	e.customPolicy(t, "no-sftp", `forbid (principal, action == Werbot::Action::"ssh.sftp", resource);`)
	var endedAt time.Time
	var reason string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var at *time.Time
		require.NoError(c, e.pool.QueryRow(context.Background(), `SELECT ended_at, coalesce(end_reason, '') FROM session
			WHERE resource_id = $1 AND command = 'internal:sftp'`, e.srv).Scan(&at, &reason))
		require.NotNil(c, at, "session still open")
		endedAt = *at
	}, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, "access_revoked", reason)
	assert.LessOrEqual(t, endedAt.Sub(called), 2*time.Second, "the revocation ends the session within 2s")

	_, _ = io.WriteString(stdin, "put f.txt upload/g.txt\n")
	_ = stdin.Close()
	var ee *exec.ExitError
	require.True(t, errors.As(cmd.Wait(), &ee), "sftp fails once the session is gone: %s", errOut.String())
	assert.NoFileExists(t, filepath.Join(e.home, "upload", "g.txt"))
	assert.True(t, e.allowed(t, e.key, "alice+srv"), "exec is not ssh.sftp")
}
