package mysqlconnector

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// marker is the password of the fake databases; tests check it never leaks.
const marker = "werbot-mysql-secret-7c1e"

// neverCaps are the flags that must never reach the database.
const neverCaps = mysql.CLIENT_COMPRESS | mysql.CLIENT_ZSTD_COMPRESSION_ALGORITHM | mysql.CLIENT_LOCAL_FILES |
	mysql.CLIENT_DEPRECATE_EOF | mysql.CLIENT_QUERY_ATTRIBUTES | mysql.CLIENT_OPTIONAL_RESULTSET_METADATA

func tcpDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// testSession is a session of resource "mysql-test" with the password marker.
func testSession() *gateway.Session {
	return &gateway.Session{Resource: gateway.Resource{Name: "mysql-test"},
		Secret: gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(marker)}, Dial: tcpDial}
}

// startDB is a fake database of account app/marker.
func startDB(t *testing.T, o mysqltest.Options) *mysqltest.DB {
	o.User, o.Password = "app", marker
	return mysqltest.Start(t, o)
}

// configOf is the plaintext config of db.
func configOf(t *testing.T, db *mysqltest.DB) *mysqlv1.Config {
	host, port, err := net.SplitHostPort(db.Addr)
	require.NoError(t, err)
	p, err := strconv.Atoi(port)
	require.NoError(t, err)
	return &mysqlv1.Config{Host: host, Port: uint32(p), TlsMode: "disable", Username: "app"} //nolint:gosec // a listener port
}

func dialTest(t *testing.T, s *gateway.Session, cfg *mysqlv1.Config, l dbLogin) (*client.Conn, error) {
	t.Helper()
	if l.User == "" {
		l.User = "app"
	}
	if l.Secret.Kind == "" {
		l.Secret = s.Secret
	}
	c, err := dialDB(t.Context(), s.Dial, cfg, l)
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

func TestDialUsesSessionDialer(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	s := testSession()
	var nets, addrs []string
	s.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		nets, addrs = append(nets, network), append(addrs, addr)
		return tcpDial(ctx, network, addr)
	}
	_, err := dialTest(t, s, configOf(t, db), dbLogin{DB: "app"})
	require.NoError(t, err)
	require.Equal(t, []string{"tcp"}, nets)
	require.Equal(t, []string{db.Addr}, addrs)
	l := db.Logins()[0]
	require.Equal(t, []any{"app", "app", uint8(45), true}, []any{l.User, l.DB, l.Collation, l.OK})

	// port 0 is 3306; a host that looks like a socket path still dials tcp
	// (go-mysql sends the password in clear over unix)
	s.Dial = func(_ context.Context, network, addr string) (net.Conn, error) {
		nets, addrs = append(nets, network), append(addrs, addr)
		return nil, errors.New("recorded, not dialed")
	}
	for host, want := range map[string]string{"db.invalid": "db.invalid:3306", "::1": "[::1]:3306", "/tmp/mysql.sock": "/tmp/mysql.sock:3306"} {
		nets, addrs = nil, nil
		_, err := dialTest(t, s, &mysqlv1.Config{Host: host, TlsMode: "disable"}, dbLogin{})
		require.Error(t, err)
		require.Equal(t, []string{"tcp"}, nets, host)
		require.Equal(t, []string{want}, addrs)
	}
}

func TestDialTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never greets
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s := testSession()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	done := make(chan error, 1)
	go func() {
		_, err := dialDB(ctx, s.Dial, &mysqlv1.Config{Host: host, Port: uint32(p), TlsMode: "disable"}, dbLogin{User: "app", Secret: s.Secret}) //nolint:gosec // a listener port
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a database that never greets holds the login past its context")
	}
}

func TestMirrorCaps(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	s := testSession()
	client := mysql.CLIENT_MULTI_STATEMENTS | mysql.CLIENT_SESSION_TRACK | mysql.CLIENT_FOUND_ROWS
	_, err := dialTest(t, s, configOf(t, db), dbLogin{Caps: client})
	require.NoError(t, err)
	got := db.Logins()[0].Caps
	require.Equal(t, client, got&client, "mirrored flags")
	require.Zero(t, got&(neverCaps|mysql.CLIENT_SSL|mysql.CLIENT_IGNORE_SPACE|mysql.CLIENT_MULTI_RESULTS|mysql.CLIENT_PS_MULTI_RESULTS))

	// each mirrored flag reaches the database only when the client sent it
	// (an approved write's connection drops CLIENT_MULTI_STATEMENTS this way)
	var all uint32
	for _, f := range mirrored {
		all |= f
	}
	_, err = dialTest(t, s, configOf(t, db), dbLogin{})
	require.NoError(t, err)
	require.Zero(t, db.Logins()[1].Caps&all, "a mirrored flag the client did not send")
}

func TestMirrorCapsRawClientFlags(t *testing.T) {
	db := startDB(t, mysqltest.Options{Caps: mysql.CLIENT_LOCAL_FILES}) // the database offers local files
	s := testSession()
	kept := mysql.CLIENT_IGNORE_SPACE | mysql.CLIENT_MULTI_RESULTS | mysql.CLIENT_PS_MULTI_RESULTS
	_, err := dialTest(t, s, configOf(t, db), dbLogin{Caps: neverCaps | kept})
	require.NoError(t, err)
	got := db.Logins()[0].Caps
	require.Zero(t, got&neverCaps, "a flag that changes the reply format or opens client files reached the database")
	require.Equal(t, kept, got&kept)
}

func TestCollationMirror(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	s := testSession()
	cases := map[uint8]uint8{200: 45, 0: 45}
	for id := range collations {
		cases[id] = id
	}
	for client, want := range cases {
		_, err := dialTest(t, s, configOf(t, db), dbLogin{Collation: client})
		require.NoError(t, err, client)
		logins := db.Logins()
		require.Equal(t, want, logins[len(logins)-1].Collation, client)
	}
}

// tlsDB is a fake database offering TLS with httptest's certificate (its
// own CA, valid for 127.0.0.1) and that certificate as PEM.
func tlsDB(t *testing.T) (*mysqltest.DB, string) {
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS()
	t.Cleanup(ts.Close)
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
	return startDB(t, mysqltest.Options{TLS: &tls.Config{Certificates: ts.TLS.Certificates, MinVersion: tls.VersionTLS12}}), ca
}

func TestTLSFor(t *testing.T) {
	db, ca := tlsDB(t)
	s := testSession()

	cfg := configOf(t, db)
	_, err := dialTest(t, s, cfg, dbLogin{})
	require.NoError(t, err)
	require.Zero(t, db.Logins()[0].Caps&mysql.CLIENT_SSL, "disable sends no CLIENT_SSL")

	for _, mode := range []string{"", "verify-full", "verify-ca"} {
		cfg.TlsMode, cfg.CaPem = mode, ca
		_, err := dialTest(t, s, cfg, dbLogin{})
		require.NoError(t, err, mode)
		logins := db.Logins()
		require.NotZero(t, logins[len(logins)-1].Caps&mysql.CLIENT_SSL, mode)
	}

	cfg.TlsMode, cfg.CaPem = "", "" // the system roots do not know the server
	_, err = dialTest(t, s, cfg, dbLogin{})
	require.Error(t, err)
	require.Equal(t, &mysql.MyError{Code: 1105, State: "HY000", Message: "werbot: connection to mysql-test failed"}, connectFailed(s, err))

	plain := startDB(t, mysqltest.Options{}) // verify-full toward a database without TLS
	_, err = dialTest(t, s, &mysqlv1.Config{Host: cfg.Host, Port: configOf(t, plain).Port}, dbLogin{})
	require.Error(t, err)
	for _, l := range plain.Logins() { // go-mysql's server may record the aborted handshake, without a user
		require.Empty(t, l.User, "no handshake response without TLS")
	}

	before := db.Conns()
	cert := gateway.Secret{Kind: string(connector.CredentialClientCert), Value: []byte("PEM")}
	_, err = dialTest(t, s, configOf(t, db), dbLogin{Secret: cert})
	require.EqualError(t, err, "client certificate requires TLS")
	require.Equal(t, before, db.Conns(), "no connection without TLS for a client certificate")
}

func TestConnectFailed(t *testing.T) {
	s := testSession()
	e := connectFailed(s, errors.New("dial tcp 10.0.0.5:3306: "+marker))
	if strings.Contains(e.Message, marker) {
		t.Fatal("a dial error reaches the client")
	}
	require.Equal(t, &mysql.MyError{Code: 1105, State: "HY000", Message: "werbot: connection to mysql-test failed"}, e)

	db := startDB(t, mysqltest.Options{LoginError: &mysql.MyError{Code: 1045, State: "28000", Message: "denied " + marker}})
	_, err := dialTest(t, s, configOf(t, db), dbLogin{})
	require.Error(t, err)
	e = connectFailed(s, err)
	if strings.Contains(e.Message, marker) {
		t.Fatal("connection error carries the secret")
	}
	require.Equal(t, &mysql.MyError{Code: 1045, State: "28000", Message: "werbot: connection to mysql-test failed: denied [redacted]"}, e)
}

func TestAgentSetup(t *testing.T) {
	for version, timeout := range map[string]string{
		"8.4.11":         "SET SESSION max_execution_time = 30000",
		"11.8.8-MariaDB": "SET SESSION max_statement_time = 30.000",
	} {
		db := startDB(t, mysqltest.Options{Version: version})
		c, err := dialTest(t, testSession(), configOf(t, db), dbLogin{})
		require.NoError(t, err)
		require.NoError(t, newDBSide(c).agentSetup(30*time.Second))
		require.Equal(t, []string{"SET SESSION TRANSACTION READ ONLY", timeout}, db.Queries(), version)
	}

	db := startDB(t, mysqltest.Options{Errors: map[string]*mysql.MyError{
		"SET SESSION TRANSACTION READ ONLY": {Code: 1227, State: "42000", Message: "no"}}})
	c, err := dialTest(t, testSession(), configOf(t, db), dbLogin{})
	require.NoError(t, err)
	err = newDBSide(c).agentSetup(time.Second)
	me, ok := errors.AsType[*mysql.MyError](err)
	require.True(t, ok, err)
	require.Equal(t, &mysql.MyError{Code: 1227, State: "42000", Message: "no"}, me, "the database's state is kept")
	require.Equal(t, []string{"SET SESSION TRANSACTION READ ONLY"}, db.Queries())
}
