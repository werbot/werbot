package mysqlconnector

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// The databases stand (deploy/e2e/databases.yaml): the password of every
// account of init-mysql.sql and init-mariadb.sql, root's, and the stand's
// TLS material (gencerts.sh).
const (
	standPassword = "werbot-stand-pw" //nolint:gosec // the stand's test accounts, not a credential
	rootPassword  = "password"
	standTLS      = "../../../deploy/e2e/databases/tls/"
)

// standDB is a server of the stand: MySQL 8.4 or MariaDB 11.
type standDB struct {
	name, host string
	port       uint32
	maria      bool
}

func (d standDB) addr() string { return net.JoinHostPort(d.host, strconv.Itoa(int(d.port))) }

// stands are the servers the environment names (make e2e-databases sets
// WERBOT_TEST_MYSQL and WERBOT_TEST_MARIADB); without either the test skips.
func stands(t *testing.T) []standDB {
	t.Helper()
	var out []standDB
	for _, s := range []struct {
		env, name string
		maria     bool
	}{{"WERBOT_TEST_MYSQL", "mysql", false}, {"WERBOT_TEST_MARIADB", "mariadb", true}} {
		addr := os.Getenv(s.env)
		if addr == "" {
			continue
		}
		host, port, err := net.SplitHostPort(addr)
		require.NoError(t, err, s.env)
		p, err := strconv.ParseUint(port, 10, 16)
		require.NoError(t, err, s.env)
		out = append(out, standDB{name: s.name, host: host, port: uint32(p), maria: s.maria})
	}
	if len(out) == 0 {
		t.Skip("WERBOT_TEST_MYSQL and WERBOT_TEST_MARIADB are not set (make e2e-databases)")
	}
	return out
}

// eachStand runs f as a subtest on every server of the stand.
func eachStand(t *testing.T, f func(t *testing.T, d standDB)) {
	for _, d := range stands(t) {
		t.Run(d.name, func(t *testing.T) { f(t, d) })
	}
}

// mysqlStand is the stand's MySQL 8.4; without it the test skips.
func mysqlStand(t *testing.T) standDB {
	t.Helper()
	for _, d := range stands(t) {
		if !d.maria {
			return d
		}
	}
	t.Skip("WERBOT_TEST_MYSQL is not set (make e2e-databases)")
	return standDB{}
}

func standFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(standTLS + name) //nolint:gosec // the stand's TLS files, fixed names
	require.NoError(t, err, "make e2e-databases runs gencerts.sh")
	return string(b)
}

// config is a resource config of d for user in database app, verify-full
// with the stand's CA.
func (d standDB) config(t *testing.T, user string) *mysqlv1.Config {
	return &mysqlv1.Config{Host: d.host, Port: d.port, Database: "app", Username: user, TlsMode: "verify-full", CaPem: standFile(t, "ca.pem")}
}

func passwordSecret(pw string) gateway.Secret {
	return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(pw)}
}

// direct logs in to d's database app as user, over TLS with the stand's CA.
func (d standDB) direct(t *testing.T, user, pw string) *client.Conn {
	t.Helper()
	c, err := client.Connect(d.addr(), user, pw, "app", func(c *client.Conn) error { c.SetTLSConfig(standTLSConfig(t)); return nil })
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (d standDB) root(t *testing.T) *client.Conn { return d.direct(t, "root", rootPassword) }

func standTLSConfig(t *testing.T) *tls.Config {
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM([]byte(standFile(t, "ca.pem"))))
	return &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

// value is the first column of the first row of query on c.
func value(t *testing.T, c *client.Conn, query string) string {
	t.Helper()
	r, err := c.Execute(query)
	require.NoError(t, err, query)
	defer r.Close()
	v, err := r.GetString(0, 0)
	require.NoError(t, err)
	return v
}

// gwServer serves the sessions of one resource, all of one user, on a
// loopback listener: every accepted connection is a Connector session.
type gwServer struct {
	addr string
	rec  *connectortest.MemRecording
	errs chan error // what each Serve returned
	stop context.CancelFunc
}

func listenGW(t *testing.T, cfg *mysqlv1.Config, secret gateway.Secret, hooks gateway.SessionHooks) *gwServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	g := &gwServer{addr: ln.Addr().String(), rec: &connectortest.MemRecording{}, errs: make(chan error, 64)}
	res := gateway.Resource{ID: uuid.New(), Name: "mysql-stand", Type: "mysql", Config: marshal(t, cfg)}
	user := gateway.User{ID: uuid.New()}
	ctx, cancel := context.WithCancel(gateway.WithHooks(context.Background(), hooks))
	g.stop = cancel
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				s := &gateway.Session{User: user, Resource: res, Secret: secret, Dial: tcpDial, Stream: nc, Recording: g.rec}
				g.errs <- Connector{}.Serve(ctx, s)
			})
		}
	})
	t.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return g
}

// connect logs in to the gateway as any user without a password.
func (g *gwServer) connect(t *testing.T) (*client.Conn, error) {
	t.Helper()
	c, err := client.Connect(g.addr, "anyone", "", "")
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

// serveErr is what the next session's Serve returned, within 5 seconds.
func (g *gwServer) serveErr(t *testing.T) error {
	t.Helper()
	select {
	case err := <-g.errs:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
		return nil
	}
}

func TestConnectorLifecycle(t *testing.T) {
	d := mysqlStand(t)
	var logs syncLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	base := runtime.NumGoroutine()

	srvEnd, cliEnd := net.Pipe()
	rec := &connectortest.MemRecording{}
	s := &gateway.Session{Resource: gateway.Resource{ID: uuid.New(), Name: "mysql-stand", Type: "mysql", Config: marshal(t, d.config(t, "werbot"))},
		Secret: passwordSecret(standPassword), Dial: tcpDial, Stream: srvEnd, Recording: rec}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Connector{}.Serve(ctx, s) }()
	c, err := client.ConnectWithDialer(t.Context(), "tcp", "gateway", "anyone", "", "",
		func(context.Context, string, string) (net.Conn, error) { return cliEnd, nil })
	require.NoError(t, err)
	require.Equal(t, "werbot@%", value(t, c, "SELECT CURRENT_USER()"))
	require.Eventually(t, func() bool { return len(rec.Entries()) == 1 }, 2*time.Second, 10*time.Millisecond, "Recording.Event gets the query line")
	require.Equal(t, "SELECT CURRENT_USER()", rec.Entries()[0].Text)

	t0 := time.Now()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "a cancel is not an error")
	case <-time.After(time.Second):
		t.Fatal("the session did not end within 1s of the cancel")
	}
	_ = c.Close()
	require.Less(t, time.Since(t0), time.Second)
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > base && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines are left after the session")

	g := listenGW(t, d.config(t, "werbot"), passwordSecret("werbot-wrong-pw-91"), gateway.SessionHooks{})
	_, err = g.connect(t)
	require.Error(t, err)
	err = g.serveErr(t)
	require.Error(t, err)
	if strings.Contains(err.Error(), "werbot-wrong-pw-91") || strings.Contains(logs.String(), "werbot-wrong-pw-91") ||
		strings.Contains(logs.String(), standPassword) {
		t.Fatal("a credential reached the error or the log")
	}
}

// syncLog is a log buffer safe for concurrent writes.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// foreignCA is a CA certificate in PEM that did not sign the stand's.
func foreignCA(t *testing.T) string {
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
}
