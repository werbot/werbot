package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// The gateway logs in to OpenBao with a workload JWT the server signs, reads
// the target password at the reference once and opens the session;
// secret.fetch records the fetch, and the health pass checks the store
// without reading a value.
func TestE2EVaultJWTPasswordSSH(t *testing.T) {
	v := startVaultStack(t)
	v.addStore(t, v.bao)
	res := v.sshResource(t, "srv", "password")

	out, code := v.exec(t, v.gwSSH, "alice+srv", "echo ok")
	require.Equal(t, 0, code, out)
	assert.Equal(t, "ok\n", out)

	sid := endedSession(t, v.stack, res)
	assert.Equal(t, map[string]any{"store": "main", "mount": "secret", "path": v.path, "version": float64(0), "session_id": sid.String()},
		v.fetchAudit(t, sid, res))
	assert.Equal(t, "closed", v.endReason(t, sid))

	v.probeNow(t)
	v.health(t, res, werbotv1.ResourceHealth_STATE_HEALTHY, "")
}

// OpenBao verifies the workload JWT with the keys at the server's
// /oauth/keys: while it finds other keys under the same key IDs there, it
// refuses the login and with it the session; with the server's own keys, and
// nothing else changed, the same session opens. When OpenBao reads the keys
// does not matter: the health pass may log in before the session does.
func TestE2EVaultJWTKeys(t *testing.T) {
	v := startVaultStack(t)
	foreign := foreignKeys(t, v.url+"/oauth/keys")
	v.keys.Store(&foreign) // before the store exists: no login came earlier
	v.addStore(t, v.bao)
	res := v.sshResource(t, "srv", "password")

	out, code := v.exec(t, v.gwSSH, "alice+srv", "echo ok")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "credential store unavailable")
	sid := endedSession(t, v.stack, res)
	assert.Equal(t, "credential store unavailable", v.fetchAudit(t, sid, res)["error"])

	v.keys.Store(nil)
	out, code = v.exec(t, v.gwSSH, "alice+srv", "echo ok")
	assert.Equal(t, 0, code, out)
	assert.Equal(t, "ok\n", out)
}

// With the store down a new session is refused after its start (reason
// error, the failed fetch audited) while an open one keeps running, and the
// health pass reports the store refusal.
func TestE2EVaultDownNewSessionDenied(t *testing.T) {
	v := startVaultStack(t)
	proxy, addr := v.proxiedBao(t)
	v.addStore(t, addr)
	res := v.sshResource(t, "srv", "password")

	c, _, err := v.dial(v.gwSSH, "alice+srv", v.key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	sess, err := c.NewSession()
	require.NoError(t, err)
	require.NoError(t, sess.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
	stdin, err := sess.StdinPipe()
	require.NoError(t, err)
	stdout, err := sess.StdoutPipe()
	require.NoError(t, err)
	var shell syncBuffer
	go func() { _, _ = io.Copy(&shell, stdout) }()
	require.NoError(t, sess.Shell())
	shellSays(t, stdin, &shell, "ready")

	proxy.down()
	out, code := v.exec(t, v.gwSSH, "alice+srv", "echo ok")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "credential store unavailable")
	sid := endedSession(t, v.stack, res)
	assert.Equal(t, "error", v.endReason(t, sid))
	assert.Equal(t, "credential store unavailable", v.fetchAudit(t, sid, res)["error"])

	shellSays(t, stdin, &shell, "alive")
	v.probeNow(t)
	v.health(t, res, werbotv1.ResourceHealth_STATE_UNHEALTHY, "credential store unavailable")
}

// shellSays sends "echo word" to an open shell and waits for its answer.
func shellSays(t *testing.T, stdin io.Writer, shell *syncBuffer, word string) {
	t.Helper()
	_, err := io.WriteString(stdin, "echo "+word+"\r")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return strings.Contains(shell.String(), word) }, 10*time.Second, 20*time.Millisecond)
}

// proxiedBao is a proxy of OpenBao (down takes the store down at once) and its base URL.
func (v *vaultStack) proxiedBao(t *testing.T) (*cutProxy, string) {
	t.Helper()
	u, err := url.Parse(v.bao)
	require.NoError(t, err)
	p := startCutProxy(t, u.Host)
	return p, "http://" + p.addr
}

// A reference to a key the secret lacks refuses the session as not found;
// the store itself answers, so the health pass keeps the resource healthy.
func TestE2EVaultRefNotFound(t *testing.T) {
	v := startVaultStack(t)
	v.addStore(t, v.bao)
	res := v.sshResource(t, "srv", "missing")

	out, code := v.exec(t, v.gwSSH, "alice+srv", "echo ok")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "credential reference not found")
	sid := endedSession(t, v.stack, res)
	assert.Equal(t, "error", v.endReason(t, sid))
	assert.Equal(t, "credential reference not found", v.fetchAudit(t, sid, res)["error"])

	v.probeNow(t)
	v.health(t, res, werbotv1.ResourceHealth_STATE_HEALTHY, "")
}

// A postgres resource logs in with the password of the test server's user
// read from OpenBao (the user may not create roles); neither that password
// nor the unique marker of a sibling key of the same secret (the read
// returns every key) is in the querylog or query_event.
func TestE2EVaultPostgresQuerylog(t *testing.T) {
	v := startVaultStack(t)
	v.addStore(t, v.bao)
	_, dbURL := dbtest.New(t) // the target: a database of its own on the test server
	pc, err := pgconn.ParseConfig(dbURL)
	require.NoError(t, err)
	secret := pc.Password
	v.root(t, "secret/data/"+v.path, map[string]any{"data": map[string]any{"password": v.marker, "pg": secret}})
	cfg := &postgresv1.Config{Host: pc.Host, Port: uint32(pc.Port), Database: pc.Database, Username: pc.User, Sslmode: "disable"}
	res := v.createResource(t, v.gatewayID, "pg", "postgres", cfg, "", true)
	v.setRef(t, res, "pg")
	v.resourceReady(t, "pg")
	ctx := context.Background()

	conn := v.pgConnect(t, "pg:"+strconv.Itoa(int(pc.Port)), pc.Database)
	var one int
	require.NoError(t, conn.QueryRow(ctx, "SELECT 1").Scan(&one))
	assert.Equal(t, 1, one)
	require.NoError(t, conn.Close(ctx))

	sid := endedSession(t, v.stack, res)
	assert.Equal(t, v.path, v.fetchAudit(t, sid, res)["path"])
	assert.NotEmpty(t, v.querylog(t, v.hc, sid, secret, v.marker))
	var leaked int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var rows int
		require.NoError(c, v.sys.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE strpos(text || db || error, $2) > 0
			OR strpos(text || db || error, $3) > 0) FROM query_event WHERE session_id = $1`, sid, secret, v.marker).Scan(&rows, &leaked))
		assert.Positive(c, rows)
	}, 20*time.Second, 200*time.Millisecond)
	if leaked != 0 {
		t.Fatal("the password reached query_event")
	}
}

// jwtLike matches a compact JWS: the workload JWT, whatever its claims.
var jwtLike = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.`)

// Neither the password read from OpenBao nor a workload JWT reaches the
// server's or the gateway's debug log, audit_event.data, the spool or the
// stored recordings; a refused fetch is covered too.
func TestE2EVaultSecretNotLeaked(t *testing.T) {
	v := startVaultStack(t)
	v.addStore(t, v.bao)
	serverLog, gatewayLog, dirs := v.loggedReplica(t)
	res := v.sshResource(t, "srv", "password")
	v.sshResource(t, "missing", "missing")

	out, code := v.exec(t, v.gwSSH, "alice+srv", "echo ok")
	require.Equal(t, 0, code, out)
	_, code = v.exec(t, v.gwSSH, "alice+missing", "echo ok")
	assert.Equal(t, 1, code)
	sid := endedSession(t, v.stack, res)
	v.fetchAudit(t, sid, res)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var n int
		require.NoError(c, v.sys.QueryRow(context.Background(), "SELECT count(*) FROM recording WHERE session_id = $1", sid).Scan(&n))
		assert.Equal(c, 1, n)
	}, 20*time.Second, 200*time.Millisecond)

	var leaked int
	require.NoError(t, v.sys.QueryRow(context.Background(), `SELECT count(*) FROM audit_event
		WHERE strpos(data::text, $1) > 0 OR data::text ~ 'eyJ[A-Za-z0-9_-]{8,}\.eyJ'`, v.marker).Scan(&leaked))
	if leaked != 0 {
		t.Fatal("the password or a JWT reached audit_event.data")
	}
	for name, log := range map[string]string{"server": serverLog.String(), "gateway": gatewayLog.String()} {
		require.NotEmpty(t, log, "the %s log is captured", name)
		if strings.Contains(log, v.marker) || jwtLike.MatchString(log) {
			t.Fatalf("the password or a JWT reached the %s log", name)
		}
	}
	assert.Contains(t, gatewayLog.String(), "session: credential reference failed", "the captured gateway log saw the fetch path")
	assert.Positive(t, scanFiles(t, dirs, v.marker), "a stored recording was scanned")
}

// scanFiles fails when a file under dirs holds marker or a JWT, searching a
// gzip file (a stored recording) decompressed; it returns the number of files
// read in a recordings directory.
func scanFiles(t *testing.T, dirs []string, marker string) (recordings int) {
	t.Helper()
	for _, dir := range dirs {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(path) //nolint:gosec // test temp dir
			if err == nil {
				b, err = gunzipped(b)
			}
			if err != nil {
				return err
			}
			if strings.Contains(path, string(filepath.Separator)+"recordings"+string(filepath.Separator)) {
				recordings++
			}
			if bytes.Contains(b, []byte(marker)) || jwtLike.Match(b) {
				t.Fatal("the password or a JWT reached a spool or recording file")
			}
			return nil
		}))
	}
	return recordings
}

// gunzipped is b decompressed, every member, when it is gzip (recording
// chunks are), else b.
func gunzipped(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
		return b, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// The recording scan finds a marker in any gzip member of a stored
// recording, and in a plain file.
func TestScanFilesGunzips(t *testing.T) {
	const marker = "scan-marker"
	var rec bytes.Buffer
	for _, chunk := range []string{"first chunk ", strings.Repeat("second chunk "+marker, 8)} {
		zw := gzip.NewWriter(&rec)
		_, err := zw.Write([]byte(chunk))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
	}
	require.False(t, bytes.Contains(rec.Bytes(), []byte(marker)), "the raw chunks hide the marker")
	for _, b := range [][]byte{rec.Bytes(), []byte("plain " + marker)} {
		out, err := gunzipped(b)
		require.NoError(t, err)
		require.True(t, bytes.Contains(out, []byte(marker)))
	}
}
