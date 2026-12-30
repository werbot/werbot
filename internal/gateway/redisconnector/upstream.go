package redisconnector

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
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
	in *gateway.Input
	w  *bufio.Writer      // to in
	ra *dbproxy.ReadAhead // of the session's replies; nil: none
}

// dialDB logs in to the database of cfg through dial (the session's
// guarded dialer) over tcp, with TLS per tls_mode, within dialTimeout; ctx
// ending aborts the login.
func dialDB(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), cfg *redisv1.Config, l login) (*dbConn, error) {
	tlsCfg, err := sdkgw.ClientTLS(cfg.GetTlsMode(), cfg.GetCaPem(), cfg.GetHost(), nil)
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
	in := gateway.NewInput(nc)
	d := &dbConn{nc: nc, r: bufio.NewReaderSize(nc, bufSize), in: in, w: bufio.NewWriterSize(in, bufSize)}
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
		out, steps = connredis.AppendCommand(out, auth), append(steps, errAuth)
	}
	if l.db != "" && l.db != "0" {
		out, steps = connredis.AppendCommand(out, [][]byte{[]byte("SELECT"), []byte(l.db)}), append(steps, errors.New("redis: SELECT "+l.db+" failed"))
	}
	if l.resp3 {
		out, steps = connredis.AppendCommand(out, [][]byte{[]byte("HELLO"), []byte("3")}), append(steps, errors.New("redis: HELLO 3 failed"))
	}
	if err := d.send(out); err != nil {
		return err
	}
	for _, failed := range steps {
		if err := d.step(failed); err != nil {
			return err
		}
	}
	return nil
}

// step reads the reply of one login step; an error reply refuses the step
// (refused).
func (d *dbConn) step(failed error) error {
	h := &headWriter{w: io.Discard}
	w := bufio.NewWriterSize(h, 16)
	_, _, err := copyReply(w, d.r, nil)
	_ = w.Flush()
	if err != nil {
		return err
	}
	if h.head[0] == '-' || h.head[0] == '!' {
		return refused(failed, h.head)
	}
	return nil
}

// refused is the error of a login step the database answered with the
// error reply head: AUTH refusing the password also wraps
// gateway.ErrTargetAuth (the session may log in again with a refetched
// value); any other refusal is failed.
func refused(failed error, head []byte) error {
	if failed == errAuth && (bytes.HasPrefix(head, []byte("-WRONGPASS")) || bytes.HasPrefix(head, []byte("-ERR invalid password"))) { //nolint:errorlint // the step's own sentinel
		return fmt.Errorf("%w: %w", errAuth, gateway.ErrTargetAuth)
	}
	return failed
}

// send writes p and flushes it.
func (d *dbConn) send(p []byte) error {
	if _, err := d.w.Write(p); err != nil {
		return err
	}
	return d.w.Flush()
}

// readAhead is a reader of the replies that reads the connection ahead on
// its own goroutine (dbproxy.ReadAhead) and tells p; close ends it.
func (d *dbConn) readAhead(p *pace) *bufio.Reader {
	d.ra = dbproxy.NewReadAhead(pacedReader{d.r, p})
	return bufio.NewReaderSize(d.ra, bufSize)
}

// close closes the connection; safe while another goroutine uses it.
func (d *dbConn) close() {
	_ = d.nc.Close()
	if d.ra != nil {
		_ = d.ra.Close()
	}
}
