package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	relayv1 "github.com/werbot/werbot/gen/werbot/relay/v1"
	"github.com/werbot/werbot/gen/werbot/relay/v1/relayv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/httpserver"
)

type callerKey struct{}

type caller struct{ orgID, instanceID uuid.UUID }

// WithCaller names the gateway instance calling Bridge: its organization and
// instance must be the ticket's.
func WithCaller(ctx context.Context, orgID, instanceID uuid.UUID) context.Context {
	return context.WithValue(ctx, callerKey{}, caller{orgID, instanceID})
}

// Bridge joins the gateway stream gw for ticketID to the browser waiting for
// it, here or on the ticket's replica over RelayService.Pipe, and returns
// once the stream is done. It spends the ticket first: a ticket that is not
// the caller's (WithCaller) closes gw not_found and stays spent. With no free
// slot for a remote bridge it returns ErrLimit and leaves gw open.
func (r *Relay) Bridge(ctx context.Context, ticketID uuid.UUID, gw Pipe) error {
	t, err := r.tickets.Consume(ctx, ticketID)
	if err != nil && !errors.Is(err, apperr.ErrNotFound) {
		_ = gw.Close(ReasonError)
		return err
	}
	if c, ok := ctx.Value(callerKey{}).(caller); err != nil || !ok || c != (caller{t.OrgID, t.InstanceID}) {
		r.reject("ticket")
		return gw.Close(ReasonNotFound)
	}
	if t.TargetServerID == r.cfg.InstanceID {
		r.handOff(ctx, ticketID, gw)
		return nil
	}
	sl := slot{slotWeb, t.UserID}
	if t.Mode == "relay" {
		sl.kind = slotSSH
	}
	if err := r.acquire(sl); err != nil {
		return err
	}
	defer r.release(sl)
	u, err := r.onlineURL(ctx, t.TargetServerID)
	if err != nil {
		r.reject("unavailable")
		_ = gw.Close(ReasonError)
		return nil
	}
	r.link(ctx, u, ticketID, gw)
	return nil
}

// link pipes gw to the replica at url until the replica's side ends; the
// pump from gw ends when gw's stream does.
func (r *Relay) link(ctx context.Context, url string, ticketID uuid.UUID, gw Pipe) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &pair{a: gw}
	// A pump blocked on gw does not read that the replica's side ended. Until the
	// limit gw takes the rest of the stream; a slower one reads error instead of
	// closed, which ends its session the same way, and can miss the last frames.
	tr := endWatcher{r.tr, func() { time.AfterFunc(httpserver.CloseLimit, func() { _ = l.Close(ReasonError) }) }}
	// Neither side compresses: SSH bytes are encrypted and terminal frames are
	// small, and a client for one stream would keep its gzip windows with it.
	cs := relayv1connect.NewRelayServiceClient(&http.Client{Transport: tr}, url, connect.WithReadMaxBytes(pipeReadMaxBytes),
		connect.WithAcceptCompression("gzip", nil, nil)).Pipe(ctx)
	// The end of ctx alone does not wake a Send that waits for the replica's
	// window once the response has started: net/http does it only when something
	// else moves on the connection. Closing the response does.
	context.AfterFunc(ctx, func() { _ = cs.CloseResponse() })
	remote := &framePipe{
		recv: func() (*relayv1.PipeFrame, error) { m, err := cs.Receive(); return m.GetFrame(), err },
		send: func(f *relayv1.PipeFrame) error { return cs.Send(&relayv1.PipeRequest{Frame: f}) },
	}
	l.b = remote
	if !r.track(l) { // the replica is stopping
		_ = gw.Close(ReasonError)
		return
	}
	defer r.untrack(l)
	if err := remote.send(&relayv1.PipeFrame{Frame: &relayv1.PipeFrame_TicketId{TicketId: ticketID.String()}}); err != nil {
		_ = l.Close(ReasonError)
		return
	}
	gw.OnTaken(remote.sendTaken)
	go pump(gw, remote, l)
	pump(remote, gw, l)
}

// pair is two joined streams; Close ends both once with one reason. a is the
// gateway's: its limit ends the request Bridge serves, whose context b lives
// in, so neither side holds up a Close for longer than httpserver.CloseLimit.
type pair struct {
	a, b Pipe
	once sync.Once
}

func (l *pair) Close(reason string) error {
	l.once.Do(func() {
		_ = l.a.Close(reason)
		_ = l.b.Close(reason)
	})
	return nil
}

// endWatcher runs ended when the stream of a request is over, also while
// nobody reads the response: the transport then closes the request's body.
type endWatcher struct {
	http.RoundTripper
	ended func()
}

func (e endWatcher) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.WithContext(req.Context()) // a copy: a RoundTripper must not change the request
	req.Body = watchedBody{req.Body, e.ended}
	return e.RoundTripper.RoundTrip(req)
}

type watchedBody struct {
	io.ReadCloser
	closed func()
}

func (b watchedBody) Close() error {
	b.closed()
	return b.ReadCloser.Close()
}

// pump copies src to dst until src ends, then closes dst with src's close
// reason (ReasonError without one); src stays open until the other pump
// closes it. So the gateway stream ends only after the browser replica's
// side did: a gateway resets its call once it reads the close, which would
// cut the frames still on their way there, the ticket among them. A failed
// dst closes the pair with ReasonError at once; src is still read to its
// end, so the close frame reaches it before the stream is torn down. When src
// ended, a client that reads slowly gets the rest before the close, without a
// limit; its own replica ends one that stopped reading.
func pump(src, dst Pipe, l *pair) {
	failed := false
	for {
		d, cols, rows, cmd, err := src.Read()
		if err != nil {
			_ = dst.Close(reasonOf(err))
			return
		}
		switch {
		case failed:
		case cmd != nil:
			err = dst.Command(cmd)
		case cols > 0:
			err = dst.Resize(cols, rows)
		default:
			err = dst.Write(d)
		}
		if err != nil {
			failed = true
			_ = l.Close(ReasonError)
		}
	}
}

// pipeService serves RelayService on the internal listener: a bridging
// replica pipes a gateway stream to the browser waiting here.
type pipeService struct{ r *Relay }

func (h pipeService) Pipe(ctx context.Context, st *connect.BidiStream[relayv1.PipeRequest, relayv1.PipeResponse]) error {
	first, err := st.Receive()
	if err != nil {
		return err
	}
	id, err := uuid.Parse(first.GetFrame().GetTicketId())
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("first frame must name a ticket"))
	}
	h.r.handOff(ctx, id, servedPipe(ctx, st))
	return nil
}

// servedPipe is the serving end of st, of a request that passed
// httpserver.KeepWriter.
func servedPipe(ctx context.Context, st *connect.BidiStream[relayv1.PipeRequest, relayv1.PipeResponse]) *framePipe {
	return &framePipe{
		recv:  func() (*relayv1.PipeFrame, error) { m, err := st.Receive(); return m.GetFrame(), err },
		send:  func(f *relayv1.PipeFrame) error { return st.Send(&relayv1.PipeResponse{Frame: f}) },
		limit: httpserver.CloseLimiter(ctx),
	}
}

// transport is the HTTP/2-only, TLS 1.3 client of the other replicas: it
// trusts only the internal CA, checks the host of internal_url and presents
// this replica's certificate.
func (r *Relay) transport() *http.Transport {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(r.ca.RootPEM())
	var protos http.Protocols
	protos.SetHTTP2(true)
	return &http.Transport{
		Protocols:       &protos,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, GetClientCertificate: r.clientCert},
		HTTP2: &http.HTTP2Config{SendPingTimeout: 5 * time.Second, PingTimeout: 5 * time.Second,
			MaxReceiveBufferPerStream: 64 << 10},
	}
}
