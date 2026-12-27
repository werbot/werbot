// Package tcpconnector is the gateway connector of the "tcp" resource type: a
// raw byte stream between the SSH front's direct-tcpip channel and a target
// port of the resource. Streams are counted, not recorded.
package tcpconnector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/werbot/werbot/internal/gateway"
)

func init() { gateway.RegisterConnector(Connector{}) }

// leaveDrain is how long input still goes to the target after the client has
// left. A target that reads none of it does not hold the session longer.
const leaveDrain = 5 * time.Second

// Connector serves "tcp" sessions.
type Connector struct{}

// Type is "tcp".
func (Connector) Type() string { return "tcp" }

// Kinds is stream only.
func (Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindStream} }

// DialsTarget marks the connector as dialing through Session.Dial.
func (Connector) DialsTarget() {}

// Serve dials the resource host at the port of s.Target and relays the stream
// both ways until both sides end, or until leaveDrain after the client left. A
// cancel of ctx closes both and is not an error. A relay panic stops the
// session and re-panics here for the pipeline.
func (Connector) Serve(ctx context.Context, s *gateway.Session) error {
	defer s.Stream.Close()
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	target, err := dial(sctx, s)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	closeBoth := func() { _ = s.Stream.Close(); _ = target.Close() }
	defer context.AfterFunc(sctx, closeBoth)()
	g := gateway.NewGuard(stop, s.Secret)
	var lost error // of the input: the client still gets all the output of a target that has ended
	g.Go(func() error { lost = send(target, s.Stream); return nil })
	g.Go(func() error { return relay(s.Stream, target, stop) })
	if err = g.Wait(); err == nil {
		err = lost // read only after Wait
	}
	closeBoth()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// dial connects to the resource host at the requested port through Session.Dial.
// The error carries no address: the target is not for the user's eyes.
func dial(ctx context.Context, s *gateway.Session) (net.Conn, error) {
	_, port, err := net.SplitHostPort(s.Target)
	if err != nil {
		return nil, gateway.ErrTargetNotAllowed
	}
	ep, _, err := s.Resource.Endpoint()
	if err != nil {
		return nil, fmt.Errorf("tcp: resource config: %w", err)
	}
	conn, err := s.Dial(ctx, "tcp", net.JoinHostPort(ep.Host, port))
	if err == nil {
		return conn, nil
	}
	if errors.Is(err, gateway.ErrTargetNotAllowed) {
		return nil, fmt.Errorf("tcp: dial target: %w", gateway.ErrTargetNotAllowed)
	}
	if oe, ok := errors.AsType[*net.OpError](err); ok {
		err = oe.Err
	}
	return nil, fmt.Errorf("tcp: dial target: %w", err)
}

// send copies the client's input to the target, then half-closes it. Input that the
// target does not take is an error, unless the session end closed the target.
func send(target io.WriteCloser, client io.Reader) error {
	in := gateway.NewInput(target)
	_, err := gateway.CopyBuffer(in, client)
	switch {
	case in.Lost(client) == nil && err == nil:
		closeWrite(target)
	case gateway.IsClosed(err):
		return nil
	}
	return err
}

// relay copies the target's output to the client, then half-closes it. A side closed
// by the session end is a normal end. So is a client that has left: stop ends the
// input after leaveDrain.
func relay(client io.WriteCloser, target io.Reader, stop func()) error {
	_, err := gateway.CopyBuffer(client, target)
	if gateway.IsClosed(err) {
		time.AfterFunc(leaveDrain, stop)
		return nil
	}
	if err == nil {
		closeWrite(client)
	}
	return err
}

// closeWrite half-closes dst (Close when it has no CloseWrite).
func closeWrite(dst io.WriteCloser) {
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = dst.Close()
}
