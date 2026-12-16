package mysqlconnector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"sync"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"

	"github.com/werbot/werbot/internal/gateway"
)

// The gateway's side of the client login: handshake v10 without CLIENT_SSL
// and CLIENT_COMPRESS, caching_sha2_password answered with fast-auth
// success, utf8mb4_general_ci.
const (
	serverVersion    = "8.4.0-werbot"
	serverCollation  = 45
	handshakeTimeout = 10 * time.Second
)

// srv is the protocol server of every session. go-mysql's constructor wants
// an RSA key for caching_sha2_password without TLS; the full
// authentication that would use it never runs (fastAuth). The key is made
// at the first session.
var srv = sync.OnceValue(func() *server.Server {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err) // crypto/rand does not fail
	}
	return server.NewServerWithAuth(serverVersion, serverCollation, mysql.AUTH_CACHING_SHA2_PASSWORD, key, nil, fastAuth{})
})

// fastAuth accepts any scramble: the gateway logs in to the database with
// the session's credential, the client proves nothing. An empty scramble
// gets OK at once, as from MySQL; any other fast-auth success, then OK.
type fastAuth struct{}

func (fastAuth) Validate(plugin string) bool { return plugin == mysql.AUTH_CACHING_SHA2_PASSWORD }

func (fastAuth) Authenticate(c *server.Conn, plugin string, data []byte) error {
	if plugin != mysql.AUTH_CACHING_SHA2_PASSWORD { // the server switches every other plugin first
		return fmt.Errorf("mysql: auth plugin %q", plugin)
	}
	if len(data) == 0 || len(data) == 1 && data[0] == 0 {
		return nil
	}
	return c.WritePacket([]byte{0, 0, 0, 0, mysql.MORE_DATE_HEADER, mysql.CACHE_SHA2_FAST_AUTH})
}

// anyUser accepts every user name; onAuth runs before the client reads OK.
type anyUser struct{ onAuth func(c *server.Conn) error }

func (anyUser) GetCredential(string) (server.Credential, bool, error) {
	return server.Credential{Passwords: []string{""}, AuthPluginName: mysql.AUTH_CACHING_SHA2_PASSWORD}, true, nil
}

func (a anyUser) OnAuthSuccess(c *server.Conn) error { return a.onAuth(c) }

func (anyUser) OnAuthFailure(*server.Conn, error) {}

// useDB takes the database of the handshake response, which go-mysql hands
// over before authentication: check decides it, db keeps it. An empty name
// is no database.
type useDB struct {
	server.EmptyHandler
	check func(db string) error
	db    *string
}

func (u useDB) UseDB(db string) error {
	if db == "" {
		return nil
	}
	if err := u.check(db); err != nil {
		return denied(err)
	}
	*u.db = db
	return nil
}

// denied is a check error as the client reads it: ERR 1227 42000 with its
// text.
func denied(err error) *mysql.MyError {
	return &mysql.MyError{Code: mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, State: "42000", Message: err.Error()}
}

// accept runs the login of the client on s.Stream. The database the client
// names passes check before authentication; any user and scramble
// authenticate; then connect runs for the database (the client's, else
// defaultDB, which passes check too) before the client reads OK. A check
// error reaches the client as denied, a connect error as connectFailed;
// accept returns either (connect's as is, for the log). The client has
// handshakeTimeout to log in; ctx ending closes the stream. Bytes the
// client sends before OK stay in go-mysql's buffer: that client's own
// session breaks, nothing reaches the database unchecked.
func accept(ctx context.Context, s *gateway.Session, defaultDB string, check func(db string) error, connect func(c *server.Conn, db string) error) (*server.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = s.Stream.Close() })
	var db string
	var checkErr, connectErr error
	checked := func(name string) error { checkErr = check(name); return checkErr }
	onAuth := func(c *server.Conn) error {
		if !stop() { // the stream is closed: the login timed out
			return ctx.Err()
		}
		if db == "" && defaultDB != "" {
			if err := checked(defaultDB); err != nil {
				return denied(err)
			}
			db = defaultDB
		}
		if connectErr = connect(c, db); connectErr != nil {
			return connectFailed(s, connectErr)
		}
		return nil
	}
	g := &greetingConn{streamConn: streamConn{s.Stream}, untracked: gateway.HooksFrom(ctx).Filter != nil}
	c, err := srv().NewCustomizedConn(g, anyUser{onAuth}, useDB{check: checked, db: &db})
	stop()
	if err != nil {
		return nil, loginError(ctx, err, checkErr, connectErr)
	}
	return c, nil
}

// loginError is the error of a failed login: the check's or connect's
// that caused it, else the handshake's (the timeout when it ran out).
func loginError(ctx context.Context, err, checkErr, connectErr error) error {
	switch {
	case checkErr != nil:
		return checkErr
	case connectErr != nil:
		return fmt.Errorf("mysql: connect: %w", connectErr)
	case ctx.Err() != nil:
		return fmt.Errorf("mysql: handshake: %w", ctx.Err())
	}
	return fmt.Errorf("mysql: handshake: %w", err)
}

// greetingConn advertises CLIENT_MULTI_STATEMENTS in the handshake packet,
// the first go-mysql writes on the stream: go-mysql's server cannot set the
// flag, and clients such as go-sql-driver send it only when the server has
// it. The gateway relays texts as they are; mirrorCaps passes the client's
// own flag on to the database. A filtered session's greeting (untracked)
// does not advertise CLIENT_SESSION_TRACK: the session state of OK packets
// is not filtered, so the database never sends it (Ruling T4-pre).
type greetingConn struct {
	streamConn
	sent      bool
	untracked bool
}

func (g *greetingConn) Write(p []byte) (int, error) {
	if !g.sent {
		g.sent = true
		multiStatements(p)
		if g.untracked {
			untrack(p)
		}
	}
	return g.streamConn.Write(p)
}

// multiStatements sets CLIENT_MULTI_STATEMENTS in the upper capability
// bytes of p, a handshake v10 packet with its header; any other p stays
// as it is.
func multiStatements(p []byte) {
	if i := upperCaps(p); i >= 0 {
		p[i] |= byte(mysql.CLIENT_MULTI_STATEMENTS >> 16)
	}
}

// untrack clears CLIENT_SESSION_TRACK in the upper capability bytes of p,
// a handshake v10 packet with its header; any other p stays as it is.
func untrack(p []byte) {
	if i := upperCaps(p); i >= 0 {
		p[i] &^= byte(mysql.CLIENT_SESSION_TRACK >> 16)
	}
}

// upperCaps is the index of the first upper capability byte of p, a
// handshake v10 packet with its header; -1 for any other p.
func upperCaps(p []byte) int {
	if len(p) < 5 || p[4] != 10 {
		return -1
	}
	v := bytes.IndexByte(p[5:], 0)
	if v < 0 {
		return -1
	}
	// version, NUL, connection id, scramble part 1, filler, caps, charset, status
	if i := 5 + v + 1 + 4 + 8 + 1 + 2 + 1 + 2; i < len(p) {
		return i
	}
	return -1
}
