package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/httpserver"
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
// window sizes are dropped, Close ends the stream with "closed". The
// gateway's end reads as io.EOF when it closed "closed", else as the
// CloseError of its reason (a refused stream reads "denied"). ctx bounds the
// setup only, like Exec.
func (r *Relay) Stream(ctx context.Context, p principal.Principal, resource, target string) (net.Conn, error) {
	pipe, err := r.internal(ctx, p, InternalTicket{Mode: "stream", Resource: resource, Target: target})
	if err != nil {
		return nil, err
	}
	local, remote := net.Pipe()
	c := &streamConn{Conn: local, pipe: pipe}
	go pipeToConn(pipe, remote, &c.end)
	go connToPipe(remote, pipe)
	return c, nil
}

// streamConn is a Stream; its end reads as the gateway's close reason.
type streamConn struct {
	net.Conn
	pipe Pipe
	end  atomic.Pointer[CloseError] // set before the far end closes, unless the reason is "closed"
}

// Close ends the stream after the data written so far, for which the gateway
// has httpserver.CloseLimit before the limit of the pipe's own Close starts.
func (c *streamConn) Close() error {
	time.AfterFunc(httpserver.CloseLimit, func() { _ = c.pipe.Close(ReasonClosed) }) // connToPipe closed it, unless its Write is blocked
	return c.Conn.Close()
}

func (c *streamConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if errors.Is(err, io.EOF) {
		if e := c.end.Load(); e != nil {
			return n, *e
		}
	}
	return n, err
}

func (r *Relay) internal(ctx context.Context, p principal.Principal, in InternalTicket) (Pipe, error) {
	return r.open(ctx, slot{slotWeb, p.UserID}, func(target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
		return r.tickets.CreateInternal(ctx, p, in, target)
	})
}

// pipeToConn copies the data of p to c until p ends, then closes c; a
// close reason other than "closed" goes to end first. A failed write closes p.
func pipeToConn(p Pipe, c net.Conn, end *atomic.Pointer[CloseError]) {
	defer func() { _ = c.Close() }()
	for {
		d, cols, _, cmd, err := p.Read()
		if err != nil {
			if r := reasonOf(err); r != ReasonClosed {
				end.Store(&CloseError{Reason: r})
			}
			return
		}
		if cols > 0 || cmd != nil {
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
