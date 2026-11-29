package relay

import (
	"context"
	"net"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/principal"
)

// InternalTicket is what an agent run opens through the gateway's internal
// entry: mode "exec" runs Command on Resource, mode "stream" opens Target on
// it ("" is the resource's own endpoint). ToolCallID is the run's tool call,
// if any. A ticket carries the principal's identity only, never its token.
type InternalTicket struct {
	Mode, Resource, Command, Target string
	ToolCallID                      *uuid.UUID
}

// Exec runs command on resource for the agent run of p through the gateway
// serving it, like Terminal; the Pipe carries the gateway's exec frames.
// ctx bounds the setup only: the stream lives until Close or its end.
func (r *Relay) Exec(ctx context.Context, p principal.Principal, resource, command string, toolCallID *uuid.UUID) (Pipe, error) {
	return r.internal(ctx, p, InternalTicket{Mode: "exec", Resource: resource, Command: command, ToolCallID: toolCallID})
}

// Stream opens target on resource for the agent run of p as a byte stream:
// window sizes are dropped, Close ends the stream with "closed" and the
// gateway's end reads as io.EOF. ctx bounds the setup only, like Exec.
func (r *Relay) Stream(ctx context.Context, p principal.Principal, resource, target string) (net.Conn, error) {
	pipe, err := r.internal(ctx, p, InternalTicket{Mode: "stream", Resource: resource, Target: target})
	if err != nil {
		return nil, err
	}
	local, remote := net.Pipe()
	go pipeToConn(pipe, remote)
	go connToPipe(remote, pipe)
	return local, nil
}

func (r *Relay) internal(ctx context.Context, p principal.Principal, in InternalTicket) (Pipe, error) {
	return r.open(ctx, func(target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
		return r.tickets.CreateInternal(ctx, p, in, target)
	})
}

// pipeToConn copies the data of p to c until p ends, then closes c; a
// failed write closes p.
func pipeToConn(p Pipe, c net.Conn) {
	defer func() { _ = c.Close() }()
	for {
		d, cols, _, err := p.Read()
		if err != nil {
			return
		}
		if cols > 0 {
			continue
		}
		if _, err := c.Write(d); err != nil {
			_ = p.Close(ReasonClosed)
			return
		}
	}
}

// connToPipe copies c to p in frames of at most pipeFrameBytes until c
// ends, then closes p with ReasonClosed.
func connToPipe(c net.Conn, p Pipe) {
	buf := make([]byte, pipeFrameBytes)
	for {
		n, err := c.Read(buf)
		if n > 0 && p.Write(buf[:n]) != nil { // pipes send before Write returns
			break
		}
		if err != nil {
			break
		}
	}
	_ = p.Close(ReasonClosed)
}
