//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh/knownhosts"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connectcli"
	"github.com/werbot/werbot/test/cluster"
)

// foreignApp is the site resource of the other organization of ForeignOrg.
const foreignApp = "rt-foreign"

// werbotHost is the host build of werbot the harness puts next to the
// certificates of the bin directory (cluster.Up).
var werbotHost = filepath.Join(filepath.Dir(cluster.CertDir), "werbot")

// local is a running werbot connect with the HTTP local port of one app.
type local struct {
	base  string // http://127.0.0.1:<port>
	token string // the port's session token: never print it
	stop  func() // ends werbot connect; Cleanup calls it too
}

// localPort runs werbot connect as alice for app and waits for the port's
// announcement.
func localPort(t *testing.T, app string) local {
	t.Helper()
	port, stdout, stop := runConnect(t, app, func(out string) bool { return portToken(out) != "" })
	return local{base: "http://127.0.0.1:" + port, token: portToken(stdout), stop: stop}
}

// runConnect runs werbot connect as alice through the pool front for resource
// on a free port, with env besides that of the test, and returns its stdout
// once announced takes it. stop sends SIGINT and expects the exit within 5 s;
// Cleanup calls it too. stdout may carry a token and is never printed.
func runConnect(t *testing.T, resource string, announced func(stdout string) bool, env ...string) (port, out string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port = strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	require.NoError(t, ln.Close())
	pool := st.Addr(t, "nginx", 2222)
	kh := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(kh, []byte(knownhosts.Line([]string{knownhosts.Normalize(pool)}, st.HostKey)+"\n"), 0o600))
	cmd := exec.Command(werbotHost, "connect", "--gateway", pool, "--login", "alice", "-i", st.KeyFile, //nolint:gosec // host build of werbot
		"--known-hosts", kh, port+":"+resource)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr lockedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	stop = sync.OnceFunc(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
			assert.NoError(t, waitErr, "werbot connect exit; stderr:\n%s", stderr.String())
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Errorf("werbot connect did not exit within 5s of SIGINT; stderr:\n%s", stderr.String())
		}
	})
	t.Cleanup(stop)
	_ = within(30*time.Second, func() bool {
		select {
		case <-done:
			return true
		default:
			return announced(stdout.String())
		}
	})
	require.True(t, announced(stdout.String()), "werbot connect announced no port for %s; stderr:\n%s", resource, stderr.String())
	return port, stdout.String(), stop
}

// portToken is the token of the curl line werbot connect prints for an
// HTTP port, or "".
func portToken(out string) string {
	for line := range strings.Lines(out) {
		_, rest, ok := strings.Cut(line, connectcli.SessionHeader+": ")
		if tok, _, found := strings.Cut(rest, `"`); ok && found {
			return tok
		}
	}
	return ""
}

// echo sends GET /echo to the local port with h (nil: none) and host as
// Host ("": the port's own), on a connection of its own.
func (l local) echo(t *testing.T, h http.Header, host string) reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.base+"/echo", nil)
	require.NoError(t, err)
	if h != nil {
		req.Header = h
	}
	if host != "" {
		req.Host = host
	}
	r, err := do(&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}, req)
	require.NoError(t, err)
	return r
}

// foreignAppSession inserts, as the stand's superuser, an organization with
// alice as its owner, a pool and the site resource foreignApp of it and an
// app session of alice on that resource, and returns the session's token.
// Cleanup deletes the organization with everything of it.
func foreignAppSession(t *testing.T) string {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	token := rand.Text()
	hash, browserHash := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(rand.Text()))
	tx, err := st.DB.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var org, session, pool, resource uuid.UUID
	row := func(dst *uuid.UUID, sql string, args ...any) {
		require.NoError(t, tx.QueryRow(ctx, sql, args...).Scan(dst))
	}
	row(&org, `INSERT INTO organization (name) VALUES ('rt-foreign') RETURNING id`)
	_, err = tx.Exec(ctx, `INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')`, org, st.AliceID)
	require.NoError(t, err)
	row(&session, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour') RETURNING id`, browserHash[:], st.AliceID, org)
	row(&pool, `INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id)
		VALUES ($1, 'pool-b', $2, 'rt') RETURNING id`, org, []byte{0})
	row(&resource, `INSERT INTO resource (org_id, name, type, category, gateway_id, config)
		VALUES ($1, $2, 'site', 'applications', $3, $4) RETURNING id`, org, foreignApp, pool, `{"upstream":"`+appUpstream+`"}`)
	_, err = tx.Exec(ctx, `INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, now() + interval '1 hour')`, org, st.AliceID, resource, pool, hash[:], session)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	t.Cleanup(func() {
		_, err := st.DB.Exec(ctx, `DELETE FROM organization WHERE id = $1`, org)
		assert.NoError(t, err)
	})
	return token
}

// endedSessions ends the open sessions of resource through Edge and returns
// every session of it once its recording verifies.
func endedSessions(t *testing.T, resource uuid.UUID) []uuid.UUID {
	t.Helper()
	ctx := context.Background()
	rows, err := st.DB.Query(ctx, `SELECT id, ended_at IS NULL FROM session WHERE resource_id = $1 ORDER BY started_at, id`, resource)
	require.NoError(t, err)
	var ids, open []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var running bool
		require.NoError(t, rows.Scan(&id, &running))
		ids = append(ids, id)
		if running {
			open = append(open, id)
		}
	}
	require.NoError(t, rows.Err())
	for _, id := range open {
		// a session that ended since the query refuses the call: that is fine
		_, _ = st.Edge.Sessions.TerminateSession(ctx, connect.NewRequest(&werbotv1.TerminateSessionRequest{Id: id.String(), Reason: "red-team"}))
	}
	for _, id := range ids {
		st.WaitVerified(t, id, cluster.UploadDrain)
	}
	return ids
}
