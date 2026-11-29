package redisconnector

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/tidwall/redcon"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// dialTimeout bounds a login to the database: the dial, TLS and setup.
const dialTimeout = 10 * time.Second

// errAuth is a login the database refused; it never holds the credential.
var errAuth = errors.New("redis: authentication failed")

// login is one login to the database of a resource: AUTH as user with
// secret (none when it is empty), then SELECT db unless it is "" or "0",
// then HELLO 3 when resp3 is set.
type login struct {
	user   string
	secret gateway.Secret
	db     string
	resp3  bool
}

// dbConn is one connection to the database.
type dbConn struct {
	nc net.Conn
	r  *bufio.Reader
	w  *bufio.Writer
}

// dialDB logs in to the database of cfg through dial (the session's
// guarded dialer) over tcp, with TLS per tls_mode, within dialTimeout; ctx
// ending aborts the login.
func dialDB(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), cfg *redisv1.Config, l login) (*dbConn, error) {
	tlsCfg, err := dbproxy.ClientTLS(cfg.GetTlsMode(), cfg.GetCaPem(), cfg.GetHost(), nil)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	port := cmp.Or(cfg.GetPort(), connredis.DefaultPort)
	nc, err := dial(ctx, "tcp", net.JoinHostPort(cfg.GetHost(), strconv.Itoa(int(port))))
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() }) // the login has no deadline of its own
	if tlsCfg != nil {
		tc := tls.Client(nc, tlsCfg)
		err, nc = tc.HandshakeContext(ctx), tc
	}
	d := &dbConn{nc: nc, r: bufio.NewReaderSize(nc, bufSize), w: bufio.NewWriterSize(nc, bufSize)}
	if err == nil {
		err = d.login(l)
	}
	if !stop() {
		err = cmp.Or(err, ctx.Err())
	}
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	return d, nil
}

// login sends the commands of l in one write and checks their replies in order.
func (d *dbConn) login(l login) error {
	var steps []error
	var out []byte
	if len(l.secret.Value) > 0 {
		auth := [][]byte{[]byte("AUTH"), l.secret.Value}
		if l.user != "" {
			auth = [][]byte{[]byte("AUTH"), []byte(l.user), l.secret.Value}
		}
		out, steps = appendCommand(out, auth), append(steps, errAuth)
	}
	if l.db != "" && l.db != "0" {
		out, steps = appendCommand(out, [][]byte{[]byte("SELECT"), []byte(l.db)}), append(steps, errors.New("redis: SELECT "+l.db+" failed"))
	}
	if l.resp3 {
		out, steps = appendCommand(out, [][]byte{[]byte("HELLO"), []byte("3")}), append(steps, errors.New("redis: HELLO 3 failed"))
	}
	if err := d.send(out); err != nil {
		return err
	}
	for _, failed := range steps {
		if ok, err := d.ok(); err != nil || !ok {
			return cmp.Or(err, failed)
		}
	}
	return nil
}

// ok reads one reply and reports whether it is not an error.
func (d *dbConn) ok() (bool, error) {
	b, err := d.r.Peek(1)
	if err != nil {
		return false, err
	}
	failed := b[0] == '-' || b[0] == '!'
	_, _, err = copyReply(bufio.NewWriterSize(io.Discard, 16), d.r, nil)
	return !failed, err
}

// send writes p and flushes it.
func (d *dbConn) send(p []byte) error {
	if _, err := d.w.Write(p); err != nil {
		return err
	}
	return d.w.Flush()
}

// close closes the connection; safe while another goroutine uses it.
func (d *dbConn) close() { _ = d.nc.Close() }

// appendCommand appends the canonical RESP of args to dst: an array of
// bulk strings (Ruling G4).
func appendCommand(dst []byte, args [][]byte) []byte {
	dst = redcon.AppendArray(dst, len(args))
	for _, a := range args {
		dst = redcon.AppendBulk(dst, a)
	}
	return dst
}
