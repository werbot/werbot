package gateway

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

const (
	// webQueue is the tickets waiting for the web front; more are dropped.
	webQueue = 64
	// ticketTTL is session.StreamTicketTTL (the gateway does not import
	// session): a ticket id seen within it is not opened again; maxTickets
	// bounds the ids kept.
	ticketTTL  = 30 * time.Second
	maxTickets = 1024
)

// webControl is what the web front needs of the control plane; *tunnelClient
// implements it.
type webControl interface {
	AuthenticateWebTicket(ctx context.Context, ticket uuid.UUID) (User, WebTicket, error)
	OpenStream(ctx context.Context, ticket uuid.UUID) (relayStream, error)
}

// streamOpen is an open_stream of the server: Kind names the input the ticket
// is for; ClientIP is the address of a relayed SSH client, else invalid.
type streamOpen struct {
	Ticket   uuid.UUID
	Kind     gatewayv1.OpenStreamKind
	ClientIP netip.Addr
}

// webFront is the browser and internal entry: for every stream ticket the
// server announces it opens the stream and serves a web terminal, a live
// view, or an agent run's exec or stream on it. A relayed SSH connection goes
// to the listener relay instead.
type webFront struct {
	ctl   webControl
	opens chan streamOpen
	relay *relayListener
	log   *slog.Logger

	mu   sync.Mutex
	seen map[uuid.UUID]time.Time // ticket ids taken, by when
}

func newWebFront(ctl webControl, logger *slog.Logger) *webFront {
	return &webFront{ctl: ctl, opens: make(chan streamOpen, webQueue), relay: newRelayListener(),
		log: logger, seen: map[uuid.UUID]time.Time{}}
}

// Serve serves every enqueued ticket in its own goroutine until ctx ends,
// then waits for them; it needs no listener. Its streams end with ctx.
func (f *webFront) Serve(ctx context.Context, p *Pipeline) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return nil
		case o := <-f.opens:
			wg.Go(func() { f.open(ctx, p, o) })
		}
	}
}

// enqueue hands o to Serve without blocking the tunnel; a ticket seen
// within ticketTTL is ignored: during a reconnect two Connect streams of this
// instance both deliver it.
func (f *webFront) enqueue(o streamOpen) {
	if !f.firstSeen(o.Ticket) {
		return
	}
	select {
	case f.opens <- o:
	default:
		f.log.Warn("web stream dropped")
	}
}

// firstSeen records ticket and reports whether it is new within ticketTTL;
// at maxTickets the oldest id makes room.
func (f *webFront) firstSeen(ticket uuid.UUID) bool {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if at, ok := f.seen[ticket]; ok && now.Sub(at) < ticketTTL {
		return false
	}
	pruneOld(f.seen, func(at time.Time) time.Time { return at }, ticketTTL, maxTickets, now)
	f.seen[ticket] = now
	return true
}

// pruneOld deletes the entries of m that are ttl old at now and, when m
// still holds limit, the oldest one: one more entry then fits.
func pruneOld[K comparable, V any](m map[K]V, at func(V) time.Time, ttl time.Duration, limit int, now time.Time) {
	maps.DeleteFunc(m, func(_ K, v V) bool { return now.Sub(at(v)) >= ttl })
	if len(m) >= limit {
		delete(m, slices.MinFunc(slices.Collect(maps.Keys(m)), func(x, y K) int { return at(m[x]).Compare(at(m[y])) }))
	}
}

// open resolves the ticket of o, opens its stream and serves it by the ticket's
// mode. A ticket the server does not resolve (foreign, spent, expired) opens
// nothing. A relay ticket has no user or mode: openRelay takes it.
func (f *webFront) open(ctx context.Context, p *Pipeline, o streamOpen) {
	if o.Kind == gatewayv1.OpenStreamKind_OPEN_STREAM_KIND_RELAY {
		f.openRelay(ctx, o)
		return
	}
	ticket := o.Ticket
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends the stream
	at := p.now()
	u, wt, err := f.ctl.AuthenticateWebTicket(ctx, ticket)
	if err != nil {
		f.log.Warn("web: ticket refused", "code", connect.CodeOf(err).String())
		return
	}
	st, err := f.ctl.OpenStream(ctx, ticket)
	if err != nil {
		f.log.Warn("web: stream not opened", "code", connect.CodeOf(err).String())
		return
	}
	switch wt.Mode {
	case "web":
		serveTerminal(ctx, p, st, webRequest(ticket, u, at, wt, KindTerminal))
	case "exec":
		serveExec(ctx, p, st, webRequest(ticket, u, at, wt, KindExec))
	case "stream":
		serveStream(ctx, p, st, webRequest(ticket, u, at, wt, KindStream))
	case "observe":
		watch(ctx, p, st, wt.SessionID)
	case "moderate":
		moderate(ctx, p, st, wt.SessionID, u)
	default:
		_ = st.Close("error")
	}
}

// watch streams session id to st until it ends: its window, then its output
// and window changes. Frames from st are read only to see its end; nothing
// reaches the session, and the session learns nothing of the observer.
func watch(ctx context.Context, p *Pipeline, st relayStream, id uuid.UUID) {
	events, leave, err := p.active.Observe(id)
	if err != nil { // errObserverLimit
		_ = st.Close("limit")
		return
	}
	defer leave()
	streamEvents(ctx, st, events, nil)
}

// moderate streams the gated session id to its moderator u on st until
// either ends, as watch does plus its events; the moderator's commands
// from st go to the session's gates, its data and windows nowhere. A
// session u cannot moderate closes st "not_found", one with maxObservers
// moderators "limit".
func moderate(ctx context.Context, p *Pipeline, st relayStream, id uuid.UUID, u User) {
	m, err := p.active.Moderate(id, u)
	if errors.Is(err, errObserverLimit) {
		_ = st.Close("limit")
		return
	}
	if err != nil {
		_ = st.Close("not_found")
		return
	}
	defer m.Leave()
	streamEvents(ctx, st, m.Events, func(c *gatewayv1.ModeratorCommand) { _ = m.Command(c) }) // an invalid command does nothing
}

// streamEvents writes events to st until they end (st closed "closed", or
// "not_found" before the first event) or st does; command takes the
// moderator commands st reads, nil drops them like every other frame.
func streamEvents(ctx context.Context, st relayStream, events <-chan ObserveEvent, command func(*gatewayv1.ModeratorCommand)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer cancel()
		for {
			_, _, _, cmd, err := st.Read()
			if err != nil {
				return
			}
			if cmd != nil && command != nil {
				command(cmd)
			}
		}
	}()
	reason := "not_found" // closed before its first event: nothing to watch
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				_ = st.Close(reason)
				return
			}
			reason = "closed"
			if err := sendEvent(st, ev); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func sendEvent(st relayStream, ev ObserveEvent) error {
	if ev.Control != nil {
		return st.Command(ev.Control)
	}
	if ev.Window.Cols > 0 {
		return st.Resize(ev.Window.Cols, ev.Window.Rows)
	}
	return st.Write(ev.Data)
}

// streamCloseReason is the close reason of a stream whose Open failed with err.
func streamCloseReason(err error) string {
	switch {
	case errors.Is(err, ErrBusy), errors.Is(err, ErrSpoolMax), errors.Is(err, ErrTooManyApprovals):
		return "limit"
	case errors.Is(err, ErrTooManySessions):
		return "user_limit"
	case errors.Is(err, ErrDenied), errors.Is(err, ErrTargetNotAllowed), errors.Is(err, ErrUnsupportedType),
		errors.Is(err, ErrUnsupportedKind), errors.Is(err, ErrApprovalDenied), errors.Is(err, ErrApprovalTimeout),
		errors.Is(err, ErrShellDenied), errors.Is(err, ErrGateDenied), errors.Is(err, ErrFilterFailed), approvalPending(err):
		return "denied"
	case errors.Is(err, ErrMFARequired):
		return "mfa_required"
	case errors.Is(err, ErrUpstreamNotConnected):
		return "not_connected"
	}
	return "error"
}
