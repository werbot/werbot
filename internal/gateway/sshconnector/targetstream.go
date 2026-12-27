package sshconnector

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// takeInput is how long a target may take the input it still holds once both
// directions have ended.
const takeInput = 60 * time.Second

// channelWindow is the window of a channel in OpenSSH and x/crypto/ssh: such a
// target holds at most that much input which it has not passed on.
const channelWindow = 2 << 20

// serveStream relays s.Stream to s.Target through the target (direct-tcpip).
func (c Connector) serveStream(ctx context.Context, s *gateway.Session) error {
	var conn net.Conn // carries client
	dial := s.Dial
	s.Dial = func(ctx context.Context, network, address string) (_ net.Conn, err error) {
		conn, err = dial(ctx, network, address)
		return conn, err
	}
	client, closeClient, err := c.dial(ctx, s)
	if err != nil {
		return err
	}
	defer closeClient()
	target, err := openStream(client, conn, dialTarget(s.Resource.Name, s.Target))
	if err != nil {
		return fmt.Errorf("ssh: open %s through the target: %w", s.Target, err)
	}
	if err := pipe(s.Stream, target, closeClient, s.Secret); err != nil {
		return fmt.Errorf("ssh: stream to resource %s (%s): %w", s.Resource.Name, s.Resource.ID, err)
	}
	return nil
}

// targetStream is a direct-tcpip channel at the target. The SSH server closes
// it once both directions have ended and its program's side has taken all input.
type targetStream struct {
	gossh.Channel
	client *gossh.Client
	conn   net.Conn      // carries client
	closed chan struct{} // the channel is closed, by the target or with its connection
	sent   int64         // bytes of input; read once the relays have ended
}

// openStream opens a channel to addr through the target of client. From now on
// a close of conn drops what it has not sent, until settle.
func openStream(client *gossh.Client, conn net.Conn, addr string) (*targetStream, error) {
	host, service, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(service, 10, 16)
	if err != nil {
		return nil, err
	}
	open := sshdgram.OpenData{Host: host, Port: uint32(port), OriginAddr: net.IPv4zero.String()}
	ch, reqs, err := client.OpenChannel("direct-tcpip", gossh.Marshal(&open))
	if err != nil {
		return nil, err
	}
	t := &targetStream{Channel: ch, client: client, conn: conn, closed: make(chan struct{})}
	go func() { gossh.DiscardRequests(reqs); close(t.closed) }()
	t.linger(0)
	return t, nil
}

func (t *targetStream) Write(p []byte) (int, error) {
	n, err := t.Channel.Write(p)
	t.sent += int64(n)
	return n, err
}

// linger sets what a close of the connection does with data that it has not
// sent: 0 drops it, -1 still sends it.
func (t *targetStream) linger(sec int) {
	if c, ok := t.conn.(interface{ SetLinger(int) error }); ok {
		_ = c.SetLinger(sec)
	}
}

// settle ends a stream whose directions have both ended. Unless the client has
// left, it waits until the target has closed the channel, at most takeInput; a
// close of the connection ends the wait. Input that the target did not take is
// an error.
func (t *targetStream) settle(left bool) error {
	if !left && t.sent > 0 {
		if err := t.taken(); err != nil {
			return err
		}
	}
	t.linger(-1)
	return nil
}

func (t *targetStream) taken() error {
	ended := make(chan error, 1)
	go func() {
		<-t.closed
		// The answer tells a channel that the target closed from a lost connection.
		_, _, err := t.client.SendRequest("keepalive@openssh.com", true, nil)
		ended <- err
	}()
	how := "within " + takeInput.String()
	select {
	case err := <-ended:
		if err == nil {
			return nil
		}
		how = "before its connection ended"
	case <-time.After(takeInput):
	}
	return fmt.Errorf("the target did not take all input %s: %d bytes sent, at most %d of them left", how, t.sent, min(t.sent, channelWindow))
}
