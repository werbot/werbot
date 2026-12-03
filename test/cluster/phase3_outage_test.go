//go:build cluster

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// Values of the phase-3 failure scenarios (13 §17, §11).
const (
	hostWeb            = "host-web" // hosttarget: logins need a target certificate
	vaultDB, vaultSSH  = "vault-db", "vault-ssh"
	storeUnavailable   = "credential store unavailable" // docs/vault.md, sdk/secrets.ErrUnavailable
	gatewayNotReady    = "Gateway is not ready, try again later"
	outageQueries      = 30 * time.Second // open database sessions keep answering this long without servers
	hostSettle         = 30 * time.Second // a host change reaching the gateways and sshd (test/sshd)
	renewedCertificate = "Renewed the certificate of host "
	queryDeadline      = 10 * time.Second // one query or connect of an open or new database session
)

// TestScenario23SignTargetCertViaOtherReplica (13 §14 multi-node 23, §11):
// gw1 gets target certificates from server1; with server1 killed it moves
// to server2, which signs the certificate of a new login to host-web, while
// the login made before the kill stays open; the host renews its own
// certificate through the API front.
func TestScenario23SignTargetCertViaOtherReplica(t *testing.T) {
	st.Healthy(t)
	p := st.SetupPhase3(t)
	t.Cleanup(func() { st.Healthy(t) })
	ctx := context.Background()
	gw1 := st.Addr(t, "nginx", 2201) // gw1 -> server1
	hostLogin(t, gw1)
	keep := OpenShell(t, st.Dial(t, gw1, "alice+"+hostWeb))
	keep.Mark(t, "before-kill")
	renewedAt := st.HostOf(t, p.Resources[hostWeb]).GetLastRenewedAt().AsTime()

	t0 := time.Now()
	_, err := st.Compose(ctx, "kill", "server1")
	require.NoError(t, err)
	moved := func() bool {
		n, err := ReadMetric(st.Addr(t, "server2", 9100), "werbot_tunnel_streams")
		return err == nil && n == 2
	}
	require.Eventually(t, moved, ReconnectMax-time.Since(t0), 50*time.Millisecond, "gw1 reconnects to server2")

	hostLogin(t, gw1)
	sid, _, instance := st.LastSession(t, p.Resources[hostWeb])
	assert.Equal(t, "gw1", instance)
	logs, err := st.Compose(ctx, "logs", "--no-color", "hosttarget")
	require.NoError(t, err)
	assert.True(t, strings.Contains(logs, "ID werbot:"+sid.String()), "sshd accepted a target certificate naming session %s", sid)
	keep.Mark(t, "after-kill")

	out, err := st.ComposeIn(ctx, "", "exec", "-T", "hosttarget", "werbot", "host", "renew")
	require.NoError(t, err, "werbot host renew through apitls")
	h := st.HostOf(t, p.Resources[hostWeb])
	assert.Contains(t, out, renewedCertificate+h.GetId()+"\n")
	assert.True(t, h.GetLastRenewedAt().AsTime().After(renewedAt), "last_renewed_at moves")
}

// TestDBSessionsSurviveServerOutage (13 §17 "server unavailable"): with
// both server replicas stopped, open PostgreSQL and Redis sessions keep
// answering (the gateway decides from its snapshot) while a new session
// is refused as not ready and never reaches the database of sessions.
func TestDBSessionsSurviveServerOutage(t *testing.T) {
	st.Healthy(t)
	st.SetupPhase3(t)
	t.Cleanup(func() { st.Healthy(t) }) // starts the servers if the test stops early
	ctx := context.Background()
	c := st.Dial(t, st.Addr(t, "nginx", 2201), "alice+"+prodDB)
	pg := pgOver(t, c, prodDB, nil)
	rdb := redisOver(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+"+prodRedis), prodRedis)
	requireAnswers(t, pg, rdb)

	stopped := dbNow(t)
	_, err := st.Compose(ctx, "stop", "server1", "server2")
	require.NoError(t, err)
	gw1 := st.Addr(t, "gw1", 9090)
	require.Eventually(t, func() bool { return Ready(gw1) == http.StatusServiceUnavailable }, 30*time.Second, 100*time.Millisecond,
		"gw1 /readyz without servers")
	for end := time.Now().Add(outageQueries); time.Now().Before(end); time.Sleep(time.Second) {
		requireAnswers(t, pg, rdb)
	}
	t0 := time.Now()
	assert.Equal(t, gatewayNotReady, channelRefusal(t, c, net.JoinHostPort(prodDB, "5432")), "a new session without servers")
	assert.LessOrEqual(t, time.Since(t0), NotReadyMax, "refusal time")

	_, err = st.Compose(ctx, "start", "server1", "server2") // not Healthy: it may restart the gateways of the open sessions
	require.NoError(t, err)
	require.NoError(t, poll(ctx, RestoreMax, func(ctx context.Context) error { return st.ready(ctx, "server1", "server2") }))
	requireAnswers(t, pg, rdb)
	var started int
	require.NoError(t, st.DB.QueryRow(ctx, `SELECT count(*) FROM session s JOIN resource r ON r.id = s.resource_id
		WHERE r.name = ANY($1) AND s.started_at >= $2`, []string{prodDB, prodRedis}, stopped).Scan(&started))
	assert.Zero(t, started, "the refused session never started")
}

// TestScenarioVaultDownActiveSessionsLive (13 §17 "Vault unavailable"):
// with OpenBao not answering, a new session on a resource whose password
// is a vault reference is refused with the store's text and ends with
// error after its failed fetch, while an open vault-db session keeps
// running. OpenBao is paused, not stopped: its dev mode keeps the stand's
// secrets in memory only.
func TestScenarioVaultDownActiveSessionsLive(t *testing.T) {
	st.Healthy(t)
	p := st.SetupPhase3(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = st.Compose(context.Background(), "unpause", "openbao") // fails only when it runs already
		st.Healthy(t)
	})
	gw1 := st.Addr(t, "nginx", 2201)
	c := st.Dial(t, gw1, "alice+"+vaultDB)
	pg := pgOver(t, c, vaultDB, nil)
	requireVaultApp(t, pg)
	out, code := Exec(t, st.Dial(t, gw1, "alice+"+vaultSSH), "echo vault-ssh") // sshtarget echoes a command
	require.Equal(t, [2]any{"vault-ssh\n", 0}, [2]any{out, code}, "vault-ssh logs in with the password from OpenBao")

	paused := dbNow(t)
	_, err := st.Compose(ctx, "pause", "openbao")
	require.NoError(t, err)
	out, code = Exec(t, st.Dial(t, gw1, "alice+"+vaultSSH), "echo vault-ssh")
	assert.Equal(t, [2]any{storeUnavailable + "\r\n", 1}, [2]any{out, code}, "a new vault-ssh session")
	err = bounded(t, vaultDB, func(ctx context.Context) error { _, err := dialPG(ctx, c, vaultDB, nil); return err })
	require.Error(t, err, "a new vault-db session")
	for _, name := range []string{vaultSSH, vaultDB} {
		id := sessionSince(t, p.Resources[name], paused)
		st.WaitEnded(t, id, "error", NotReadyMax)
		assert.Equal(t, storeUnavailable, fetchError(t, id), "secret.fetch of the refused %s session", name)
	}
	requireVaultApp(t, pg)
}

// hostLogin requires alice's "id -un" on host-web through the gateway at
// addr to answer alice within hostSettle: the target CA signs her login.
func hostLogin(t *testing.T, addr string) {
	t.Helper()
	err := poll(context.Background(), hostSettle, func(context.Context) error {
		c, err := st.dial(addr, "alice+"+hostWeb)
		if err != nil {
			return err
		}
		defer c.Close()
		out, _, err := run(c, "id -un")
		if err == nil && out != "alice\n" {
			err = fmt.Errorf("id -un: %q", out)
		}
		return err
	})
	require.NoError(t, err, "alice logs in to %s", hostWeb)
}

// redisOver is one Redis connection to resource over a direct-tcpip channel
// of c, as alice; Cleanup closes it.
func redisOver(t *testing.T, c *gossh.Client, resource string) *redis.Conn {
	t.Helper()
	target := net.JoinHostPort(resource, "6379")
	// -2: no socket deadlines, which an ssh channel refuses; bounded limits the waits
	rdb := redis.NewClient(&redis.Options{Addr: target, Protocol: 2, DisableIdentity: true, PoolSize: 1, ReadTimeout: -2, WriteTimeout: -2,
		Dialer: func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", target) }})
	conn := rdb.Conn()
	t.Cleanup(func() { _ = conn.Close(); _ = rdb.Close() })
	return conn
}

// requireAnswers requires a read on each open session: PostgreSQL and Redis.
func requireAnswers(t *testing.T, pg *pgx.Conn, rdb *redis.Conn) {
	t.Helper()
	var n int
	err := bounded(t, prodDB, func(ctx context.Context) error { return pg.QueryRow(ctx, "SELECT count(*) FROM orders").Scan(&n) })
	require.NoError(t, err, "query in the open %s session", prodDB)
	assert.Equal(t, 3, n)
	var v string
	err = bounded(t, prodRedis, func(ctx context.Context) (err error) { v, err = rdb.Get(ctx, "order:1").Result(); return err })
	require.NoError(t, err, "command in the open %s session", prodRedis)
	assert.Equal(t, "widget", v)
}

// requireVaultApp requires the open vault-db session to run as vault_app,
// the role whose password only OpenBao holds.
func requireVaultApp(t *testing.T, pg *pgx.Conn) {
	t.Helper()
	var who string
	err := bounded(t, vaultDB, func(ctx context.Context) error { return pg.QueryRow(ctx, "SELECT current_user").Scan(&who) })
	require.NoError(t, err, "query in the open %s session", vaultDB)
	assert.Equal(t, "vault_app", who)
}

// bounded runs f with a context of queryDeadline and fails the test when f
// has not returned by then: an ssh channel takes no deadline, so a hung
// session would otherwise hold the shard until go test -timeout.
func bounded(t *testing.T, what string, f func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), queryDeadline)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(queryDeadline + time.Second):
		t.Fatalf("%s did not answer within %s", what, queryDeadline)
		return nil
	}
}

// sessionSince is the first session of resource started at or after since.
func sessionSince(t *testing.T, resource uuid.UUID, since time.Time) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, poll(context.Background(), NotReadyMax, func(ctx context.Context) error {
		return st.DB.QueryRow(ctx, `SELECT id FROM session WHERE resource_id = $1 AND started_at >= $2
			ORDER BY started_at LIMIT 1`, resource, since).Scan(&id)
	}), "a session of %s since %s", resource, since)
	return id
}

// fetchError is the error of the secret.fetch event of session id.
func fetchError(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var msg string
	require.NoError(t, poll(context.Background(), NotReadyMax, func(ctx context.Context) error {
		return st.DB.QueryRow(ctx, `SELECT coalesce(data->>'error', '') FROM audit_event
			WHERE action = 'secret.fetch' AND data->>'session_id' = $1`, id.String()).Scan(&msg)
	}), "secret.fetch of session %s", id)
	return msg
}

// pgOver connects pgx as alice to the app database of resource over a new
// direct-tcpip channel of c, as werbot connect opens one: a new session on
// the gateway c is connected to. Gateway notices go to onNotice (nil: none);
// Cleanup closes the connection.
func pgOver(t *testing.T, c *gossh.Client, resource string, onNotice func(*pgconn.Notice)) *pgx.Conn {
	t.Helper()
	var conn *pgx.Conn
	err := bounded(t, resource, func(ctx context.Context) (err error) { conn, err = dialPG(ctx, c, resource, onNotice); return err })
	require.NoError(t, err, "connect to %s", resource)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// dialPG is pgOver without a test: the error of a refused session.
func dialPG(ctx context.Context, c *gossh.Client, resource string, onNotice func(*pgconn.Notice)) (*pgx.Conn, error) {
	target := net.JoinHostPort(resource, "5432")
	cc, err := pgx.ParseConfig("postgres://alice@" + target + "/app?sslmode=disable")
	if err != nil {
		return nil, err
	}
	cc.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cc.DialFunc = func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", target) }
	if onNotice != nil {
		cc.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { onNotice(n) }
	}
	return pgx.ConnectConfig(ctx, cc)
}

// channelRefusal opens a new direct-tcpip channel to target over c (a new
// session) and returns the gateway's refusal text; an opened channel or
// another error fails the test.
func channelRefusal(t *testing.T, c *gossh.Client, target string) string {
	t.Helper()
	conn, err := c.Dial("tcp", target)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("a new session to %s opened", target)
	}
	oe, ok := errors.AsType[*gossh.OpenChannelError](err)
	require.True(t, ok, "not a refused channel: %v", err)
	assert.Equal(t, gossh.Prohibited, oe.Reason, "refusal reason")
	return oe.Message
}
