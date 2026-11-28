package mysqlconnector

import (
	"context"
	"errors"
	"net"
	"slices"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
)

// probeUser is the account a probe logs in as, without a password.
const probeUser = "werbot_probe"

// aliveCodes are the login errors of a database that answers: access
// denied (1045, 1698), an auth plugin it cannot use (1524, 1251) and
// required secure transport (3159).
var aliveCodes = []uint16{mysql.ER_ACCESS_DENIED_ERROR, mysql.ER_ACCESS_DENIED_NO_PASSWORD_ERROR,
	mysql.ER_PLUGIN_IS_NOT_LOADED, mysql.ER_NOT_SUPPORTED_AUTH_MODE, 3159}

var errLoginPanic = errors.New("mysql: malformed answer from the database")

// Probe checks that the database of r answers a login: it dials through
// dial, starts TLS as tls_mode says (without a client certificate) and
// completes a handshake as werbot_probe with an empty password; a login or
// an alive code means alive. It never sends the resource's user or a
// credential, and never ends a handshake early while TLS succeeds: MySQL
// counts those toward max_connect_errors and then blocks the gateway's
// host. A TLS failure (no TLS on the database, a certificate that does not
// verify) does end it early and counts.
func (Connector) Probe(ctx context.Context, r gateway.Resource, dial func(ctx context.Context, network, address string) (net.Conn, error)) (err error) {
	defer recoverLogin(&err)
	cfg, err := resourceConfig(r)
	if err != nil {
		return err
	}
	c, err := dialDB(ctx, dial, cfg, dbLogin{User: probeUser})
	if err == nil {
		_ = c.Close()
		return nil
	}
	if me, ok := errors.AsType[*mysql.MyError](err); ok && slices.Contains(aliveCodes, me.Code) {
		return nil
	}
	return err
}

// recoverLogin turns a panic of go-mysql during a database login (it
// dereferences nil on a public key reply that is not PEM) into
// errLoginPanic. Defer it in the function that dials.
func recoverLogin(err *error) {
	if recover() != nil {
		*err = errLoginPanic
	}
}
