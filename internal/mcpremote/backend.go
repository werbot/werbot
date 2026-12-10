package mcpremote

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protodelim"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/relay"
)

// maxExecFrame is the largest exec frame read from the gateway.
const maxExecFrame = 64 << 10

var (
	errNoPrincipal = errors.New("the tool call has no agent principal")
	errNoExit      = errors.New("the gateway ended the command without an exit code")
)

// remoteBackend reaches the gateway through the relay's internal entry as
// the principal of the call's ctx, and the server API in process. Only the
// principal and the ticket fields leave: the client's token never does.
type remoteBackend struct {
	d   Dialer
	api mcpserver.AgentAPI
}

func (b remoteBackend) API() mcpserver.AgentAPI { return b.api }

// Dial opens a stream to the resource's own endpoint; a stream the gateway
// refuses reads as its refusal, as on stdio (db_query answers denied).
func (b remoteBackend) Dial(ctx context.Context, resource string) (net.Conn, error) {
	p, ok := principal.From(ctx)
	if !ok || !p.IsAgent() {
		return nil, errNoPrincipal
	}
	c, err := b.d.Stream(ctx, p, resource, "")
	if err != nil {
		return nil, err
	}
	return refusingConn{c}, nil
}

// refusingConn reads the "denied" and "not_connected" ends of a stream as
// the gateway's refusal texts.
type refusingConn struct{ net.Conn }

// refusals are the texts of the stream ends refusingConn reads as refusals.
var refusals = map[string]mcpserver.Refusal{relay.ReasonDenied: "Access denied", relay.ReasonNotConnected: "mcp upstream not connected"}

func (c refusingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if ce, ok := errors.AsType[relay.CloseError](err); ok && refusals[ce.Reason] != "" {
		return n, refusals[ce.Reason]
	}
	return n, err
}

// Exec runs command on resource as the tool call of ctx; the gateway's exec
// frames feed Stdout and Stderr, then Wait reports the exit code.
func (b remoteBackend) Exec(ctx context.Context, resource, command string) (mcpserver.ExecResult, error) {
	p, ok := principal.From(ctx)
	if !ok || !p.IsAgent() {
		return mcpserver.ExecResult{}, errNoPrincipal
	}
	var call *uuid.UUID
	if id, ok := mcpserver.ToolCallFrom(ctx); ok {
		call = &id
	}
	pipe, err := b.d.Exec(ctx, p, resource, command, call)
	if err != nil {
		return mcpserver.ExecResult{}, err
	}
	return execResult(pipe), nil
}

// execResult reads the exec frames of pipe: stdout and stderr chunks, then
// the exit code. Close ends both outputs and closes pipe "closed" once.
func execResult(pipe relay.Pipe) mcpserver.ExecResult {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	var code int
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, err = readFrames(pipe, outW, errW)
		_ = outW.Close()
		_ = errW.Close()
	}()
	closeOnce := sync.OnceValue(func() error {
		_ = outR.Close()
		_ = errR.Close()
		return pipe.Close(relay.ReasonClosed)
	})
	return mcpserver.ExecResult{Stdout: outR, Stderr: errR, Close: closeOnce,
		Wait: func() (int, error) { <-done; return code, err }}
}

// readFrames copies the output frames of pipe to stdout and stderr until
// the exit frame; an end before it is the stream's close reason.
func readFrames(pipe relay.Pipe, stdout, stderr io.Writer) (int, error) {
	r := bufio.NewReader(&pipeReader{p: pipe})
	opts := protodelim.UnmarshalOptions{MaxSize: maxExecFrame}
	for {
		var f gatewayv1.ExecFrame
		if err := opts.UnmarshalFrom(r, &f); err != nil {
			if errors.Is(err, io.EOF) {
				err = errNoExit
			}
			return 0, err
		}
		var werr error
		switch x := f.GetFrame().(type) {
		case *gatewayv1.ExecFrame_Stdout:
			_, werr = stdout.Write(x.Stdout)
		case *gatewayv1.ExecFrame_Stderr:
			_, werr = stderr.Write(x.Stderr)
		case *gatewayv1.ExecFrame_ExitCode:
			return int(x.ExitCode), nil
		}
		if werr != nil {
			return 0, werr
		}
	}
}

// pipeReader reads the data frames of a Pipe as bytes; windows and
// moderator frames are dropped.
type pipeReader struct {
	p   relay.Pipe
	buf []byte
}

func (r *pipeReader) Read(b []byte) (int, error) {
	for len(r.buf) == 0 {
		d, cols, _, _, err := r.p.Read()
		if err != nil {
			return 0, err
		}
		if cols == 0 {
			r.buf = d
		}
	}
	n := copy(b, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}
