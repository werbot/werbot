package connectcli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/coder/websocket"
)

// relayLogin is the age of a connection up to which its end may be the
// gateway's limit for a login: 10 seconds, plus the time to end the stream.
const relayLogin = 30 * time.Second

// closedByGateway is the regular end of a relayed connection by the gateway.
type closedByGateway string

func (e closedByGateway) Error() string { return string(e) }

// relayConn is a relayed connection that reads the relay's end as a reason.
type relayConn struct {
	net.Conn
	opened time.Time
}

func (c *relayConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		err = c.reason(err)
	}
	return n, err
}

// reason is err, the end of the connection, as the user reads it. The codes
// are those of the server's relay.
func (c *relayConn) reason(err error) error {
	const closed = "the gateway closed the relayed connection"
	if end, ok := errors.AsType[websocket.CloseError](err); ok && end.Reason == "user_limit" {
		return errors.New("you have too many connections open through the server; close some and try again")
	}
	switch websocket.CloseStatus(err) {
	case 4004:
		return errors.New("the gateway is no longer reachable through the server")
	case 4008:
		return errors.New("the server has too many open connections; try again later")
	case websocket.StatusInternalError:
		return errors.New("the server lost the gateway or could not reach it; try again later")
	}
	switch {
	case err != io.EOF: //nolint:errorlint // only the bare one is a regular close, a wrapped one is a broken connection
		return fmt.Errorf("the relayed connection broke: %w", err)
	case time.Since(c.opened) < relayLogin:
		return closedByGateway(closed + "; if you were logging in, the login must finish within 10 seconds")
	}
	return closedByGateway(closed)
}
