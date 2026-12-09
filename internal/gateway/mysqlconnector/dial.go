package mysqlconnector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/connector"
	connmysql "github.com/werbot/werbot/internal/connector/mysql"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// dialTimeout bounds a login to the database: the dial and its handshake.
const dialTimeout = 10 * time.Second

// mirrored are the client capabilities a login to the database repeats
// when the client sent them; nothing else of the client's flags passes.
var mirrored = []uint32{mysql.CLIENT_FOUND_ROWS, mysql.CLIENT_IGNORE_SPACE, mysql.CLIENT_MULTI_STATEMENTS,
	mysql.CLIENT_MULTI_RESULTS, mysql.CLIENT_PS_MULTI_RESULTS, mysql.CLIENT_SESSION_TRACK}

// unmirrored are the flags a login never sends, whatever go-mysql's
// defaults: compression, client files and reply formats the relay does not
// speak. go-mysql cannot send CLIENT_OPTIONAL_RESULTSET_METADATA.
const unmirrored = mysql.CLIENT_COMPRESS | mysql.CLIENT_ZSTD_COMPRESSION_ALGORITHM | mysql.CLIENT_LOCAL_FILES |
	mysql.CLIENT_DEPRECATE_EOF | mysql.CLIENT_QUERY_ATTRIBUTES

// collations are the client collation ids a login repeats; any other is
// utf8mb4_general_ci, the gateway's own.
var collations = map[uint8]string{8: "latin1_swedish_ci", 33: "utf8_general_ci", 45: "utf8mb4_general_ci", 46: "utf8mb4_bin",
	63: "binary", 192: "utf8_unicode_ci", 224: "utf8mb4_unicode_ci", 255: "utf8mb4_0900_ai_ci"}

// dbLogin is one login to the database of a resource.
type dbLogin struct {
	User, DB  string
	Secret    gateway.Secret // a password, or a client certificate and key in one PEM
	Caps      uint32         // the client's raw capability flags
	Collation uint8          // the client's collation id
}

// dialDB logs in to the database of cfg through dial (the session's
// guarded dialer) over tcp, with TLS per tls_mode, within dialTimeout; ctx
// ending aborts the login.
func dialDB(ctx context.Context, dial client.Dialer, cfg *mysqlv1.Config, l dbLogin) (*client.Conn, error) {
	var password string
	var clientCert []byte
	switch connector.CredentialKind(l.Secret.Kind) {
	case connector.CredentialPassword:
		password = string(l.Secret.Value)
	case connector.CredentialClientCert:
		clientCert = l.Secret.Value
	}
	tlsCfg, err := sdkgw.ClientTLS(cfg.GetTlsMode(), cfg.GetCaPem(), cfg.GetHost(), clientCert)
	if err != nil {
		return nil, err
	}
	opts := []client.Option{mirrorCaps(l.Caps), collation(l.Collation)}
	if tlsCfg != nil {
		opts = append(opts, func(c *client.Conn) error { c.SetTLSConfig(tlsCfg); return nil })
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	stop := func() bool { return true }
	guarded := func(ctx context.Context, network, addr string) (net.Conn, error) {
		nc, err := dial(ctx, network, addr)
		if err == nil { // go-mysql's handshake has no deadline of its own
			stop = context.AfterFunc(ctx, func() { _ = nc.Close() })
		}
		return nc, err
	}
	port := cmp.Or(uint16(cfg.GetPort()), connmysql.DefaultPort) //nolint:gosec // Validate caps the port at 65535
	addr := net.JoinHostPort(cfg.GetHost(), strconv.Itoa(int(port)))
	c, err := client.ConnectWithDialer(ctx, "tcp", addr, l.User, password, l.DB, guarded, opts...)
	if err != nil {
		return nil, err
	}
	if !stop() {
		_ = c.Close()
		return nil, ctx.Err()
	}
	return c, nil
}

// mirrorCaps sets the mirrored flags present in the client's raw flags caps
// and clears unmirrored ones.
func mirrorCaps(caps uint32) client.Option {
	return func(c *client.Conn) error {
		for _, f := range mirrored {
			if caps&f != 0 {
				if err := c.SetCapability(f); err != nil {
					return err
				}
			}
		}
		c.UnsetCapability(unmirrored)
		return nil
	}
}

// collation repeats the client's collation id.
func collation(id uint8) client.Option {
	return func(c *client.Conn) error { return c.SetCollation(cmp.Or(collations[id], collations[serverCollation])) }
}

// targetAuth marks the database's refusal of the credential (ERR 1045,
// ER_ACCESS_DENIED_ERROR) as gateway.ErrTargetAuth; any other error stays.
func targetAuth(err error) error {
	if me, ok := errors.AsType[*mysql.MyError](err); ok && me.Code == mysql.ER_ACCESS_DENIED_ERROR {
		return fmt.Errorf("%w: %w", gateway.ErrTargetAuth, err)
	}
	return err
}

// connectFailed is the client's ERR for a failed database login: 1105
// HY000 naming the resource; an error the database sent keeps its code and
// state and adds its message without the credential. Dial and TLS errors
// add nothing: Serve returns them for the gateway log.
func connectFailed(s *gateway.Session, err error) *mysql.MyError {
	e := &mysql.MyError{Code: mysql.ER_UNKNOWN_ERROR, State: "HY000", Message: dbproxy.ConnectionFailed(s.Resource.Name)}
	if me, ok := errors.AsType[*mysql.MyError](err); ok {
		e.Code, e.State = me.Code, cmp.Or(me.State, e.State)
		e.Message += ": " + s.Secret.Redact(me.Message)
	}
	return e
}

// agentSetup makes the session of an agent read-only, with its statement
// timeout.
func (d *dbSide) agentSetup(timeout time.Duration) error {
	for _, q := range []string{"SET SESSION TRANSACTION READ ONLY", timeoutSet(d.GetServerVersion(), timeout)} {
		if err := d.query(q, nil); err != nil {
			return err
		}
	}
	return nil
}

// timeoutSet sets the statement timeout of a session on a server of
// version: MySQL counts max_execution_time in milliseconds, MariaDB
// max_statement_time in seconds.
func timeoutSet(version string, timeout time.Duration) string {
	if strings.Contains(version, "MariaDB") {
		return "SET SESSION max_statement_time = " + strconv.FormatFloat(timeout.Seconds(), 'f', 3, 64)
	}
	return "SET SESSION max_execution_time = " + strconv.FormatInt(timeout.Milliseconds(), 10)
}
