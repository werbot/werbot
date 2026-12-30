package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// webRequest is the OpenRequest of stream ticket wt of user u, who was
// authenticated at at, as kind: the ticket's user, resource, command, target
// and tool call, decided on the requester's IP. u carries wt, which Open
// checks the request against.
func webRequest(ticket uuid.UUID, u User, at time.Time, wt WebTicket, kind Kind) OpenRequest {
	u.Ticket = &wt
	return OpenRequest{Front: "web", Transport: "internal", Kind: kind,
		Identity: Identity{Method: "web-ticket", Value: ticket.String()}, Handshake: &Handshake{User: u, At: at},
		Resource: wt.Resource, ClientIP: wt.ClientIP, Window: wt.Window, Command: wt.Command, Target: wt.Target, ToolCall: wt.ToolCall}
}

// webTicketMatches refuses a request of a web identity that is not exactly
// the stream ticket u was found by: its kind, resource, command and target
// on res.
func webTicketMatches(u User, r OpenRequest, res Resource) error {
	wt := u.Ticket
	switch {
	case r.Identity.Method != "web-ticket":
		return nil
	case wt == nil || wt.Kind != r.Kind || wt.Resource != r.Resource || wt.Command != r.Command || ticketTarget(*wt, res) != r.Target:
		return ErrDenied
	}
	return nil
}

// ticketTarget is the target of ticket wt on res: an empty stream target is
// the resource's default target.
func ticketTarget(wt WebTicket, res Resource) string {
	if wt.Target == "" && wt.Kind == KindStream {
		return defaultTarget(res)
	}
	return wt.Target
}

// defaultTarget is the resource name on the first port of its endpoint, as a
// stdio client dials it; "" for an endpoint without ports.
func defaultTarget(res Resource) string {
	ep, ok, err := res.Endpoint()
	if err != nil || !ok || len(ep.Ports) == 0 {
		return ""
	}
	return net.JoinHostPort(res.Name, strconv.Itoa(int(ep.Ports[0].Port)))
}

// serveExec opens the exec r on st and runs it: its output and then its exit
// code go as exec frames, and st closes "closed". An Open error is written
// to stderr as on SSH, with exit code 1, and closes st by its kind. A close
// of st ends the open or the run.
func serveExec(ctx context.Context, p *Pipeline, st relayStream, r OpenRequest) {
	out := newExecFrames(st)
	r.Notice = out.Stderr()
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go cancelOnEnd(st, cancel)
	s, c, err := openWeb(sctx, p, r)
	if err != nil {
		say(out.Stderr(), openText(err, r.Resource, r.Kind, p.ctl.Policy()))
		_ = out.Exit(1)
		_ = st.Close(streamCloseReason(err))
		return
	}
	_ = st.Close(runExec(sctx, p, s, c, out))
}

// runExec runs s on c with its output to out and returns the close reason of
// its stream: "closed" after the exit frame; "error" for a run without exit
// code (a connector error, said on stderr; a gateway cut), with no exit frame.
func runExec(ctx context.Context, p *Pipeline, s *Session, c Connector, out *execFrames) string {
	var code atomic.Int64
	code.Store(-1)
	s.Exec = &Exec{Command: s.Command, Stdin: strings.NewReader(""), Stdout: out.Stdout(), Stderr: out.Stderr(),
		SetExitStatus: func(c int) { code.Store(int64(c)) }}
	err := p.Run(ctx, s, c)
	if connectorFailed(ctx, s, err) {
		say(out.Stderr(), runText(err, s.Resource.Name))
	}
	if n := code.Load(); err != nil || s.cut || n < 0 || out.Exit(int(n)) != nil {
		return "error"
	}
	return "closed"
}

// openWeb opens r and finds the connector of its session; a type without
// one aborts the session as ErrUnsupportedType. A drain waits until ctx ends:
// the caller cancels it after it closed its stream, or the client is gone.
func openWeb(ctx context.Context, p *Pipeline, r OpenRequest) (*Session, Connector, error) {
	context.AfterFunc(ctx, p.active.front())
	s, err := p.Open(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	c, ok := LookupConnector(s.Resource.Type)
	if !ok { // Open found it; registrations are never removed
		p.abort(s)
		return nil, nil, ErrUnsupportedType
	}
	return s, c, nil
}

// serveStream opens the stream r on st and runs it: data frames are its
// bytes both ways, windows are dropped. An empty target is the resource's
// default target. The stream is accepted before StartSession, so a
// PreSession runs on it. An Open error closes st by its kind, without text;
// a PreSession that served the stream closes it "closed". A connector
// failure or a gateway cut closes st "error", any other end "closed".
func serveStream(ctx context.Context, p *Pipeline, st relayStream, r OpenRequest) {
	if res, ok := p.ctl.Policy().Resource(r.Resource); ok && r.Target == "" {
		r.Target = defaultTarget(res)
	}
	in := newWebTerminal(st) // its windows go unread
	r.Accept = func() (io.ReadWriteCloser, error) { return in, nil }
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go in.pump(cancel)
	defer in.Close()
	s, c, err := openWeb(sctx, p, r)
	switch {
	case errors.Is(err, ErrHandled): // a PreSession served it (a cancel request)
		_ = st.Close("closed")
		return
	case err != nil:
		_ = st.Close(streamCloseReason(err))
		return
	}
	if s.Stream == nil {
		s.Stream = in
	}
	// the pipeline logs connector errors
	if err := p.Run(sctx, s, c); connectorFailed(sctx, s, err) || s.cut {
		_ = st.Close("error")
		return
	}
	_ = st.Close("closed")
}

// cancelOnEnd reads st until it ends and cancels with its end: a close by
// the other side as closed, a broken stream with causeLost. Data and windows
// are dropped.
func cancelOnEnd(st relayStream, cancel context.CancelCauseFunc) {
	for {
		if _, _, _, _, err := st.Read(); err != nil {
			cancel(endCauseOf(err))
			return
		}
	}
}
