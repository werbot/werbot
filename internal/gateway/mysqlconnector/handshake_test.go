package mysqlconnector

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// recConn records what the client read (in the test goroutine).
type recConn struct {
	net.Conn
	got bytes.Buffer
}

func (c *recConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.got.Write(p[:n])
	return n, err
}

// login is one client login through accept over a pipe.
type login struct {
	cli     *client.Conn
	cliErr  error
	srvErr  error
	read    []byte // what the client read
	srvConn *server.Conn
}

// pipeLogin runs accept on s (its Stream one end of a pipe) and a go-mysql
// client logging in as user/password to db on the other end.
func pipeLogin(t *testing.T, s *gateway.Session, password, db, defaultDB string, check func(string) error, connect func(*server.Conn, string) error) login {
	t.Helper()
	srvEnd, cliEnd := net.Pipe()
	s.Stream = srvEnd
	rec := &recConn{Conn: cliEnd}
	var l login
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.srvConn, l.srvErr = accept(t.Context(), s, defaultDB, check, connect)
	}()
	l.cli, l.cliErr = client.ConnectWithDialer(t.Context(), "tcp", "gateway", "anyone", password, db,
		func(context.Context, string, string) (net.Conn, error) { return rec, nil })
	if l.cliErr != nil {
		_ = cliEnd.Close()
	}
	<-done
	t.Cleanup(func() { _ = srvEnd.Close(); _ = cliEnd.Close() })
	l.read = rec.got.Bytes()
	return l
}

func allow(string) error { return nil }

func noConnect(*server.Conn, string) error { return nil }

// greeting is the server version, capability flags and auth plugin of the
// handshake packet at the start of b.
func greeting(t *testing.T, b []byte) (version string, caps uint32, plugin string) {
	t.Helper()
	p := b[4 : 4+packetLen(b)]
	require.Equal(t, byte(10), p[0])
	version, rest, _ := strings.Cut(string(p[1:]), "\x00")
	q := []byte(rest)[4+8+1:] // connection id, scramble part 1, filler
	caps = uint32(binary.LittleEndian.Uint16(q)) | uint32(binary.LittleEndian.Uint16(q[5:]))<<16
	q = q[2+1+2+2+1+10+13:] // caps, charset, status, caps, auth length, reserved, scramble part 2
	plugin, _, _ = strings.Cut(string(q), "\x00")
	return version, caps, plugin
}

var fastAuthOK = []byte{2, 0, 0, 2, mysql.MORE_DATE_HEADER, mysql.CACHE_SHA2_FAST_AUTH}

func TestHandshakeFastAuth(t *testing.T) {
	l := pipeLogin(t, testSession(), "anything", "", "", allow, noConnect)
	require.NoError(t, l.cliErr)
	require.NoError(t, l.srvErr)
	require.True(t, bytes.Contains(l.read, append(bytes.Clone(fastAuthOK), 7, 0, 0, 3, mysql.OK_HEADER)), "fast auth success before OK")
	version, caps, plugin := greeting(t, l.read)
	require.Equal(t, "8.4.0-werbot", version)
	require.Equal(t, mysql.AUTH_CACHING_SHA2_PASSWORD, plugin)
	require.Zero(t, caps&(mysql.CLIENT_SSL|mysql.CLIENT_COMPRESS|mysql.CLIENT_LOCAL_FILES))
	require.Equal(t, uint8(255), l.srvConn.Charset())

	l = pipeLogin(t, testSession(), "", "", "", allow, noConnect)
	require.NoError(t, l.cliErr)
	require.NoError(t, l.srvErr)
	require.False(t, bytes.Contains(l.read, fastAuthOK), "an empty password gets OK at once")
}

func TestGreetingMultiStatements(t *testing.T) {
	l := pipeLogin(t, testSession(), "", "", "", allow, noConnect)
	require.NoError(t, l.cliErr)
	_, caps, plugin := greeting(t, l.read)
	require.NotZero(t, caps&mysql.CLIENT_MULTI_STATEMENTS, "the greeting advertises multi statements (Ruling T10-a)")
	require.Equal(t, mysql.AUTH_CACHING_SHA2_PASSWORD, plugin, "nothing else of the greeting moves")
	require.Zero(t, l.srvConn.Capability()&mysql.CLIENT_MULTI_STATEMENTS, "go-mysql's client did not ask for it")

	for _, p := range [][]byte{{1, 0, 0, 0, mysql.OK_HEADER}, {5, 0, 0, 0, 10, 'v', 'e', 'r'}} {
		before := bytes.Clone(p)
		multiStatements(p)
		require.Equal(t, before, p, "another packet or a short greeting stays as it is")
	}
}

func TestHandshakeNativeClientSwitched(t *testing.T) {
	srvEnd, cliEnd := net.Pipe()
	t.Cleanup(func() { _ = srvEnd.Close(); _ = cliEnd.Close() })
	s := testSession()
	s.Stream = srvEnd
	done := make(chan error, 1)
	go func() { _, err := accept(t.Context(), s, "", allow, noConnect); done <- err }()

	r, w := bufio.NewReader(cliEnd), bufio.NewWriter(cliEnd)
	read := func(wantSeq byte) []byte {
		seq, p, err := readPacket(r, nil)
		require.NoError(t, err)
		require.Equal(t, wantSeq, seq)
		return p
	}
	read(0) // greeting
	caps := mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_LONG_PASSWORD
	resp := binary.LittleEndian.AppendUint32(nil, caps)
	resp = append(resp, 0, 0, 0, 0, 45)
	resp = append(resp, make([]byte, 23)...)
	resp = append(resp, "anyone\x00"...)
	resp = append(append(resp, 20), bytes.Repeat([]byte{7}, 20)...)
	resp = append(resp, mysql.AUTH_NATIVE_PASSWORD+"\x00"...)
	require.NoError(t, writePacket(w, 1, resp))
	require.NoError(t, w.Flush())

	sw := read(2)
	require.Equal(t, mysql.EOF_HEADER, sw[0])
	plugin, _, _ := strings.Cut(string(sw[1:]), "\x00")
	require.Equal(t, mysql.AUTH_CACHING_SHA2_PASSWORD, plugin)
	require.NoError(t, writePacket(w, 3, bytes.Repeat([]byte{9}, 32)))
	require.NoError(t, w.Flush())
	require.Equal(t, []byte{mysql.MORE_DATE_HEADER, mysql.CACHE_SHA2_FAST_AUTH}, read(4))
	require.Equal(t, mysql.OK_HEADER, read(5)[0])
	require.NoError(t, <-done)
}

func TestHandshakeDatabaseChecked(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	s := testSession()
	var checked, connected []string
	check := func(name string) error {
		checked = append(checked, name)
		if name == "prod" {
			return errors.New("werbot: database prod is not allowed")
		}
		return nil
	}
	connect := func(_ *server.Conn, name string) error {
		connected = append(connected, name)
		_, err := dialTest(t, s, configOf(t, db), dbLogin{DB: name})
		return err
	}

	l := pipeLogin(t, s, "x", "prod", "app", check, connect)
	require.Equal(t, &mysql.MyError{Code: 1227, State: "42000", Message: "werbot: database prod is not allowed"}, unwrapMy(t, l.cliErr))
	require.EqualError(t, l.srvErr, "werbot: database prod is not allowed")
	require.Equal(t, []string{"prod"}, checked)
	require.Empty(t, connected)
	require.Equal(t, 0, db.Conns())

	checked = nil
	l = pipeLogin(t, s, "x", "", "app", check, connect)
	require.NoError(t, l.cliErr)
	require.Equal(t, []string{"app"}, checked, "no database from the client: the resource's is checked")
	require.Equal(t, []string{"app"}, connected)

	checked, connected = nil, nil
	l = pipeLogin(t, s, "x", "app2", "app", check, connect)
	require.NoError(t, l.cliErr)
	require.Equal(t, []string{"app2"}, checked)
	require.Equal(t, []string{"app2"}, connected)

	checked = nil
	l = pipeLogin(t, s, "x", "", "prod", check, connect)
	require.Equal(t, uint16(1227), unwrapMy(t, l.cliErr).Code)
	require.Equal(t, []string{"prod"}, checked)
}

func unwrapMy(t *testing.T, err error) *mysql.MyError {
	t.Helper()
	me, ok := errors.AsType[*mysql.MyError](err)
	require.True(t, ok, err)
	return me
}

func TestHandshakeDBUnavailable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close()) // nothing listens
	s := testSession()
	host, port, _ := net.SplitHostPort(addr)
	p, _ := strconv.Atoi(port)
	cfg := &mysqlv1.Config{Host: host, Port: uint32(p), TlsMode: "disable"} //nolint:gosec // a listener port
	connect := func(_ *server.Conn, name string) error {
		_, err := dialDB(t.Context(), s.Dial, cfg, dbLogin{User: "app", DB: name, Secret: s.Secret})
		return err
	}
	l := pipeLogin(t, s, "x", "", "", allow, connect)
	me := unwrapMy(t, l.cliErr)
	if strings.Contains(me.Message, marker) || strings.Contains(me.Message, port) {
		t.Fatal("the client error names the secret or the address")
	}
	require.Equal(t, &mysql.MyError{Code: 1105, State: "HY000", Message: "werbot: connection to mysql-test failed"}, me)
	require.Error(t, l.srvErr)
	require.Contains(t, l.srvErr.Error(), "connect", "Serve returns the cause for the gateway log")
}

func TestHandshakeTimeout(t *testing.T) {
	srv() // the key outside the bubble: its generation takes real time
	synctest.Test(t, func(t *testing.T) {
		srvEnd, cliEnd := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, cliEnd) }() // reads the greeting, never answers
		s := testSession()
		s.Stream = srvEnd
		start := time.Now()
		_, err := accept(context.Background(), s, "", allow, noConnect)
		require.Error(t, err)
		require.Equal(t, handshakeTimeout, time.Since(start))
		_, err = cliEnd.Write([]byte{1})
		require.ErrorIs(t, err, io.ErrClosedPipe, "the stream is closed")
	})
}
