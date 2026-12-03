//go:build unix

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// TestE2ESFTPPutGet: OpenSSH sftp puts, gets, lists, renames and removes
// through the gateway byte for byte, also a file holding the session secret
// with output masking on; the session is an exec of internal:sftp with a
// querylog recording of kind file lines only, one per operation, the whole
// transfers with their sha256, and queries counts the lines.
func TestE2ESFTPPutGet(t *testing.T) {
	e := newSFTPEnv(t, false)
	ctx := context.Background()
	_, err := werbotv1connect.NewSettingsServiceClient(e.aliceHTTP(t), e.url).UpdateSettings(ctx, connect.NewRequest(&werbotv1.UpdateSettingsRequest{
		Settings: &werbotv1.OrgSettings{MaskOutput: "all"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"mask_output"}}}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		stdout, _, code := e.execSplit(t, "echo "+e.target.Password)
		return stdout == "[masked]\n" && code == 0
	}, settle, 100*time.Millisecond)

	data := make([]byte, 256<<10)
	_, err = rand.Read(data)
	require.NoError(t, err)
	secret := []byte("password=" + e.target.Password + "\n")
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "a.bin"), data, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "secret.txt"), secret, 0o600))

	_, stderr, code := e.sftp(t, e.keyFile, strings.Join([]string{
		"put a.bin upload/a.bin", "put secret.txt upload/secret.txt", "get upload/a.bin b.bin", "get upload/secret.txt s.txt",
		"ls upload", "rename upload/a.bin upload/c.bin", "rm upload/secret.txt"}, "\n")+"\n")
	require.Zero(t, code, "stderr: %s", stderr)
	got, err := os.ReadFile(filepath.Join(e.local, "b.bin"))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(data, got), "get returns the bytes put")
	onTarget, err := os.ReadFile(filepath.Join(e.home, "upload", "c.bin"))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(data, onTarget), "the target holds the bytes put, renamed")
	if got, err := os.ReadFile(filepath.Join(e.local, "s.txt")); err != nil || !bytes.Equal(got, secret) {
		t.Fatal("the file holding the session secret did not come back byte for byte")
	}
	assert.NoFileExists(t, filepath.Join(e.home, "upload", "a.bin"))
	assert.NoFileExists(t, filepath.Join(e.home, "upload", "secret.txt"))

	sid := e.sftpSessions(t, 1)[0]
	var format string
	var queries int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT r.format, s.queries FROM session s JOIN recording r ON r.session_id = s.id
		WHERE s.id = $1`, sid).Scan(&format, &queries))
	assert.Equal(t, "querylog", format)
	lines := e.fileLog(t, sid, string(secret))
	assert.Equal(t, len(lines), queries, "queries counts the lines")
	for _, l := range lines {
		assert.Equal(t, "file", l.Kind, "%+v", l)
	}
	sum := sha256.Sum256(data)
	upload := filepath.Join(e.home, "upload")
	var opens int
	for _, l := range lines {
		if l.Command == "open "+upload+"/a.bin" {
			opens++
			assert.Equal(t, hex.EncodeToString(sum[:]), l.SHA256, "a whole transfer has its sha256: %+v", l)
			assert.Equal(t, int64(len(data)), l.Bytes)
		}
	}
	assert.Equal(t, 2, opens, "the put and the get of a.bin")
	assert.Equal(t, []string{"write"}, lineOf(t, lines, "posix-rename@openssh.com "+upload+"/a.bin -> "+upload+"/c.bin").Classes)
	assert.Equal(t, []string{"destructive"}, lineOf(t, lines, "remove "+upload+"/secret.txt").Classes)
	assert.Equal(t, "allow", lineOf(t, lines, "opendir "+upload).Decision)
}

// TestE2ESCPUsesSFTP: OpenSSH 9 and newer scp copies over SFTP, so the
// copy is an SFTP session, not an exec of scp.
func TestE2ESCPUsesSFTP(t *testing.T) {
	if major := opensshRelease(t); major < 9 {
		t.Skipf("OpenSSH %d scp uses the scp protocol", major)
	}
	e := newSFTPEnv(t, false)
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "f.txt"), []byte("scp\n"), 0o600))
	stderr, code := e.scp(t, "f.txt", e.remote("upload/"))
	require.Zero(t, code, "stderr: %s", stderr)
	assert.FileExists(t, filepath.Join(e.home, "upload", "f.txt"))
	e.sftpSessions(t, 1)
	var execs int
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM session WHERE resource_id = $1 AND command LIKE 'scp %'", e.srv).Scan(&execs))
	assert.Zero(t, execs)
}

// TestE2ESCPLegacyExecPath: scp -O runs scp -t on the target as an exec,
// whose paths the stage 11b folder rules check: a copy outside the only
// folder is refused and leaves no file.
func TestE2ESCPLegacyExecPath(t *testing.T) {
	e := newSFTPEnv(t, true)
	require.NoError(t, os.WriteFile(filepath.Join(e.local, "f.txt"), []byte("legacy\n"), 0o600))
	stderr, code := e.scp(t, "-O", "f.txt", e.remote("upload/"))
	require.Zero(t, code, "stderr: %s", stderr)
	assert.FileExists(t, filepath.Join(e.home, "upload", "f.txt"))
	var command string
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT command FROM session WHERE resource_id = $1 AND command LIKE 'scp %'", e.srv).Scan(&command))
	assert.True(t, strings.HasPrefix(command, "scp -t "), "scp -O is an exec of scp -t: %q", command)

	e.pathRule(t, "only", "write", "", "~/upload/**")
	require.Eventually(t, func() bool { // before the rule applies the probe fails at the target: no such directory
		_, stderr, code := e.execSplit(t, "touch /nonexistent-werbot-probe/x")
		return stderr == outsideDenied && code == 1
	}, settle, 100*time.Millisecond)

	stderr, code = e.scp(t, "-O", "f.txt", e.remote(e.other+"/"))
	assert.NotZero(t, code)
	assert.Contains(t, stderr, "path outside allowed folders")
	assert.NoFileExists(t, filepath.Join(e.other, "f.txt"))
	var execs int
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM session WHERE resource_id = $1 AND command LIKE 'scp %'", e.srv).Scan(&execs))
	assert.Equal(t, 1, execs, "the refused exec starts no session")
}

// TestE2ESFTPAgentDenied: the agent baseline forbids ssh.sftp, and a custom
// permit for agents does not lift it: an agent run's certificate that runs
// read commands is refused the subsystem, with a session.deny of the run
// and no session.
func TestE2ESFTPAgentDenied(t *testing.T) {
	e := newSFTPEnv(t, false)
	e.setSSHAddress(t)
	_, p := e.cliLogin(t, false)
	e.customPolicy(t, "agents-sftp", `permit (principal is Werbot::Agent, action == Werbot::Action::"ssh.sftp", resource);`)
	e.probeRules(t)
	ctx := context.Background()
	agent, err := p.ExchangeAgent(ctx, "e2e", "e2e-test", "sftp")
	require.NoError(t, err)
	signer, err := agent.Signer(ctx)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, agent.WriteKey(dir))
	c, _, err := e.dial(e.gwSSH, "alice+srv", signer)
	require.NoError(t, err)
	out, err := run(c, "uname")
	_ = c.Close()
	require.NoError(t, err)
	assert.Equal(t, "Linux\n", out, "the run's certificate runs read commands")

	_, stderr, code := e.sftp(t, filepath.Join(dir, "id_ed25519"), "ls\n")
	assert.NotZero(t, code)
	assert.Contains(t, stderr, "Access denied")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, e.auditCount(c, "session.deny", "agent_run_id", agent.RunID.String()))
	}, 20*time.Second, 200*time.Millisecond)
	var sessions int
	require.NoError(t, e.pool.QueryRow(ctx, "SELECT count(*) FROM session WHERE agent_run_id = $1 AND command = 'internal:sftp'",
		agent.RunID).Scan(&sessions))
	assert.Zero(t, sessions, "a refused subsystem opens no session")
}
