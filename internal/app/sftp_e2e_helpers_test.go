//go:build unix

package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// sftpEnv is a stack whose target serves sftp with OpenSSH sftp-server in
// home, with resource srv bound to alice and alice's key in keyFile.
// home (symlinks resolved, as the target's REALPATH reports it) holds
// upload/ and docs/; other is a directory beside home, outside it.
type sftpEnv struct {
	*stack
	srv                         uuid.UUID
	keyFile, home, other, local string // local is the client's directory
}

// newSFTPEnv starts the stack; with shell the target runs commands with
// /bin/sh in home (sshtest.Shell). The test is skipped without OpenSSH sftp-server, sftp and scp, or fails
// when CI=true.
func newSFTPEnv(t *testing.T, shell bool) sftpEnv {
	t.Helper()
	sshtest.SFTPServer(t)
	opensshClient(t, "sftp")
	opensshClient(t, "scp")
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	e := sftpEnv{home: filepath.Join(root, "home"), other: filepath.Join(root, "other"), local: t.TempDir()}
	for _, d := range []string{e.home, e.other, filepath.Join(e.home, "upload"), filepath.Join(e.home, "docs")} {
		require.NoError(t, os.Mkdir(d, 0o700))
	}
	opts := []sshtest.Option{sshtest.SFTP(e.home)}
	if shell {
		opts = append(opts, sshtest.Shell(e.home))
	}
	e.stack = startStack(t, opts...)
	e.srv = e.addResource(t, "srv", "ssh")
	e.keyFile = e.addKeyFile(t)
	require.Eventually(t, func() bool { return e.allowed(t, e.key, "alice+srv") }, settle, 100*time.Millisecond)
	return e
}

// opensshClient is the path of the OpenSSH client name. Without it the test
// is skipped, or fails when CI=true (CI runners ship OpenSSH).
func opensshClient(t *testing.T, name string) string {
	t.Helper()
	bin, err := exec.LookPath(name)
	switch {
	case err == nil:
		return bin
	case os.Getenv("CI") == "true":
		t.Fatalf("OpenSSH %s not found", name)
	default:
		t.Skipf("OpenSSH %s not found", name)
	}
	return ""
}

// opensshRelease is the major version ssh -V reports (opensshVersion).
func opensshRelease(t *testing.T) int {
	t.Helper()
	out, err := exec.Command(opensshClient(t, "ssh"), "-V").CombinedOutput() //nolint:gosec,noctx // the ssh binary from PATH
	require.NoError(t, err)
	m := opensshVersion.FindSubmatch(out)
	require.NotNil(t, m, "not OpenSSH: %q", out)
	major, _ := strconv.Atoi(string(m[1]))
	return major
}

// openssh is the OpenSSH client name with key against the gateway, without
// config, agent or known hosts, in the local directory; it is killed after 60s.
func (e sftpEnv) openssh(t *testing.T, name, key string, args ...string) *exec.Cmd {
	t.Helper()
	_, port, err := net.SplitHostPort(e.gwSSH)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	base := []string{"-F", "/dev/null", "-i", key, "-P", port, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR"}
	cmd := exec.CommandContext(ctx, opensshClient(t, name), append(base, args...)...) //nolint:gosec // test clients, temp files and loopback gateway
	cmd.Dir, cmd.Env = e.local, []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.local}
	return cmd
}

// dest is alice on srv at the gateway, as OpenSSH clients name it.
func (e sftpEnv) dest() string {
	host, _, _ := net.SplitHostPort(e.gwSSH)
	return "alice+srv@" + host
}

// remote is the scp operand of path on srv.
func (e sftpEnv) remote(path string) string { return e.dest() + ":" + path }

// sftpCmd is sftp -b - as alice on srv with key and batch on stdin (paths
// relative to local and home).
func (e sftpEnv) sftpCmd(t *testing.T, key, batch string) *exec.Cmd {
	t.Helper()
	cmd := e.openssh(t, "sftp", key, "-b", "-", e.dest())
	cmd.Stdin = bytes.NewBufferString(batch)
	return cmd
}

// sftp runs sftpCmd and returns its stdout, stderr and exit code.
func (e sftpEnv) sftp(t *testing.T, key, batch string) (stdout, stderr string, code int) {
	t.Helper()
	return result(e.sftpCmd(t, key, batch))
}

// scp runs scp with alice's key and args (see remote) and returns its stderr
// and exit code.
func (e sftpEnv) scp(t *testing.T, args ...string) (stderr string, code int) {
	t.Helper()
	_, stderr, code = result(e.openssh(t, "scp", e.keyFile, args...))
	return stderr, code
}

// result runs cmd and returns its stdout, stderr and exit code (-1: not started).
func result(cmd *exec.Cmd) (stdout, stderr string, code int) {
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return out.String(), errOut.String(), 0
	case errors.As(err, &ee):
		return out.String(), errOut.String(), ee.ExitCode()
	}
	return out.String(), errOut.String() + err.Error(), -1
}

// rawSFTP is an SFTP client of alice on srv over an in-process SSH
// connection: it reads the STATUS messages OpenSSH clients do not print.
func (e sftpEnv) rawSFTP(t *testing.T) *sftptest.Client {
	t.Helper()
	conn, _, err := e.dial(e.gwSSH, "alice+srv", e.key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	sess, err := conn.NewSession()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	w, err := sess.StdinPipe()
	require.NoError(t, err)
	r, err := sess.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, sess.RequestSubsystem("sftp"))
	c, err := sftptest.NewClient(struct {
		io.Reader
		io.Writer
	}{r, w})
	require.NoError(t, err)
	return c
}

// probeRules creates a deny rule for egress commands on srv and waits until
// the gateway refuses one: a snapshot holds every rule, so the rules created
// before it have reached the gateway too. The target never runs the probe.
func (e sftpEnv) probeRules(t *testing.T) {
	t.Helper()
	e.commandRule(t, e.srv, "deny", "probe", "egress")
	require.Eventually(t, func() bool {
		_, stderr, code := e.execSplit(t, "curl -s https://example.com")
		return stderr == "Command denied: probe\r\n" && code == 1
	}, settle, 100*time.Millisecond)
}

// pathRule creates the path rule effect paths for access with message for
// every user on srv.
func (e sftpEnv) pathRule(t *testing.T, effect, access, message string, paths ...string) string {
	t.Helper()
	res, err := e.api.pol.CreatePathRule(context.Background(), connect.NewRequest(&werbotv1.CreatePathRuleRequest{
		Name: effect + "-" + access, Paths: paths, Access: access, Effect: effect, Message: message,
		Subjects: &werbotv1.Subjects{AllUsers: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{e.srv.String()}}}))
	require.NoError(t, err)
	return res.Msg.GetRule().GetId()
}

// sftpSessions are the ids of the ended SFTP sessions on srv, oldest first,
// once there are n.
func (e sftpEnv) sftpSessions(t *testing.T, n int) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		rows, err := e.pool.Query(context.Background(), `SELECT id FROM session WHERE resource_id = $1
			AND command = 'internal:sftp' AND ended_at IS NOT NULL ORDER BY started_at`, e.srv)
		require.NoError(c, err)
		ids, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(c, err)
		assert.Len(c, ids, n)
	}, 20*time.Second, 100*time.Millisecond)
	return ids
}

// fileLine is what the test reads of a querylog line of an SFTP session.
type fileLine struct {
	Kind      string   `json:"kind"`
	Command   string   `json:"command"`
	Classes   []string `json:"classes"`
	Bytes     int64    `json:"bytes"`
	SHA256    string   `json:"sha256"`
	Decision  string   `json:"decision"`
	PolicyIDs []string `json:"policy_ids"`
	Error     string   `json:"error"`
}

// fileLog waits up to 20s for the verified querylog of SFTP session sid;
// neither the resource password nor any of secrets is in it.
func (e sftpEnv) fileLog(t *testing.T, sid uuid.UUID, secrets ...string) []fileLine {
	t.Helper()
	hc := e.aliceHTTP(t)
	var body []byte
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.url+"/api/recordings/"+sid.String()+".querylog", nil)
		require.NoError(c, err)
		res, err := hc.Do(req)
		require.NoError(c, err)
		defer res.Body.Close() //nolint:errcheck // test client
		body, err = io.ReadAll(res.Body)
		require.NoError(c, err)
		require.Equal(c, http.StatusOK, res.StatusCode)
		assert.Equal(c, "true", res.Header.Get("X-Werbot-Recording-Verified"))
	}, 20*time.Second, 200*time.Millisecond)
	for _, secret := range append(secrets, e.target.Password) {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatal("a secret reached the querylog")
		}
	}
	var lines []fileLine
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		var l fileLine
		require.NoError(t, json.Unmarshal(sc.Bytes(), &l), "a querylog line is JSON")
		lines = append(lines, l)
	}
	return lines
}

// lineOf is the first querylog line whose command is cmd.
func lineOf(t *testing.T, lines []fileLine, cmd string) fileLine {
	t.Helper()
	for _, l := range lines {
		if l.Command == cmd {
			return l
		}
	}
	t.Fatalf("no querylog line %q in %+v", cmd, lines)
	return fileLine{}
}
