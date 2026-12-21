package tunnel

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// streamOpenTimeout bounds the ticket read before open_stream.
const streamOpenTimeout = 2 * time.Second

// ctlKind is what a control message asks a Connect stream to send.
type ctlKind uint8

const (
	approvalDecided    ctlKind = iota // the decision of approval id
	openStream                        // open_stream for ticket id
	terminate                         // terminate for session id
	resendTerminations                // every pending terminate of the instance
	mfaConfirmed                      // mfa_confirmed for challenge id
)

// ctlMsg is one entry of a stream's control queue.
type ctlMsg struct {
	kind ctlKind
	id   uuid.UUID
	to   *stream               // the stream of the queue, set by Hub.enqueue
	open *gatewayv1.OpenStream // openStream only: what to send, nil until the ticket was read
}

// StreamOpen queues open_stream for payload "<instance_id>:<ticket_id>" on
// that instance's streams on this replica. A full queue drops it: the
// browser's wait times out.
func (h *Hub) StreamOpen(payload string) {
	inst, id, ok := h.parsePayload("stream_open", payload)
	if ok && h.enqueue(inst, ctlMsg{kind: openStream, id: id}, false) {
		h.logger().Warn("tunnel: stream open dropped", "instance_id", inst)
	}
}

// SessionTerminate queues terminate for payload "<instance_id>:<session_id>"
// on that instance's streams on this replica. A full queue closes the
// stream: the reconnected gateway gets the terminate resent.
func (h *Hub) SessionTerminate(payload string) {
	inst, id, ok := h.parsePayload("session_terminate", payload)
	if ok && h.enqueue(inst, ctlMsg{kind: terminate, id: id}, true) {
		h.logger().Warn("tunnel: terminate overflow", "instance_id", inst)
	}
}

// parsePayload splits "<instance_id>:<id>"; a malformed payload is logged by
// its length and the instance id, if that parsed, never by its content.
func (h *Hub) parsePayload(channel, payload string) (inst, id uuid.UUID, ok bool) {
	a, b, _ := strings.Cut(payload, ":")
	inst, err := uuid.Parse(a)
	if err != nil {
		h.logger().Warn("tunnel: ignoring "+channel+" payload", "payload_len", len(payload))
		return uuid.Nil, uuid.Nil, false
	}
	if id, err = uuid.Parse(b); err != nil {
		h.logger().Warn("tunnel: ignoring "+channel+" payload", "payload_len", len(payload), "instance_id", inst)
		return uuid.Nil, uuid.Nil, false
	}
	return inst, id, true
}

// enqueue puts m on the queue of every stream of instance inst (uuid.Nil:
// every stream) without blocking and reports whether a queue was full; a
// full queue closes its stream with "overflow" when overflowCloses.
func (h *Hub) enqueue(inst uuid.UUID, m ctlMsg, overflowCloses bool) (overflow bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// ponytail: linear scan over the replica's streams; index them by instance if NOTIFY volume grows
	for _, set := range h.streams {
		for s := range set {
			if inst != uuid.Nil && s.gw.InstanceID != inst {
				continue
			}
			m.to = s
			select {
			case s.ctl <- m:
			default:
				overflow = true
				if overflowCloses {
					s.close(unavailable("overflow"))
				}
			}
		}
	}
	return overflow
}

// sendControl sends what control message m asks for on the stream of g.
func (hd *Handler) sendControl(ctx context.Context, st *connectStream, g Gateway, m ctlMsg) error {
	switch m.kind {
	case approvalDecided:
		return hd.sendDecision(ctx, st, g, m.id)
	case openStream:
		if m.open == nil {
			go hd.readOpenStream(ctx, m) // a slow read must not hold back a terminate, decision or snapshot
			return nil
		}
		return st.Send(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_OpenStream{OpenStream: m.open}})
	case terminate:
		return sendTerminate(st, m.id)
	case mfaConfirmed:
		return sendMFAConfirmed(st, m.id)
	default:
		return hd.resendTerminations(ctx, st, g)
	}
}

// readOpenStream reads the ticket of m and queues its open_stream on the same
// stream: of a relay ticket with that kind and the client's address, of any
// other with the ticket only. A ticket that cannot be read within
// streamOpenTimeout and the life of the stream (ctx), or that finds the queue
// full, is dropped: the client's wait times out.
func (hd *Handler) readOpenStream(ctx context.Context, m ctlMsg) {
	ctx, cancel := context.WithTimeout(ctx, streamOpenTimeout)
	defer cancel()
	g := m.to.gw
	mode, clientIP, err := hd.d.Sessions.StreamOpenInfo(ctx, g.OrgID, g.InstanceID, m.id)
	if err != nil {
		hd.log.Warn("tunnel: stream open dropped", "instance_id", g.InstanceID, "error", err)
		return
	}
	m.open = &gatewayv1.OpenStream{TicketId: m.id.String()}
	if mode == "relay" {
		m.open.Kind = gatewayv1.OpenStreamKind_OPEN_STREAM_KIND_RELAY
		if clientIP.IsValid() {
			m.open.ClientIp = clientIP.String()
		}
	}
	select {
	case m.to.ctl <- m: // never closed: a message for an ended stream is garbage
	default:
		hd.log.Warn("tunnel: stream open dropped", "instance_id", g.InstanceID)
	}
}

// resend sends what a (re)connected gateway may have missed: approval
// decisions, pending terminations and confirmed MFA challenges.
func (hd *Handler) resend(ctx context.Context, st *connectStream, g Gateway) error {
	if err := hd.resendDecided(ctx, st, g); err != nil {
		return err
	}
	if err := hd.resendTerminations(ctx, st, g); err != nil {
		return err
	}
	return hd.resendMFAConfirmed(ctx, st, g)
}

// resendTerminations sends terminate for every open session of g asked to
// end; a failed read only logs, the stream lives.
func (hd *Handler) resendTerminations(ctx context.Context, st *connectStream, g Gateway) error {
	ids, err := hd.d.Sessions.PendingTerminations(ctx, g.OrgID, g.InstanceID)
	if err != nil {
		hd.log.Warn("tunnel: resend terminations", "instance_id", g.InstanceID, "error", err)
		return nil
	}
	for _, id := range ids {
		if err := sendTerminate(st, id); err != nil {
			return err
		}
	}
	return nil
}

// sendTerminate asks the gateway to end session id; the requester's reason
// stays in the audit log.
func sendTerminate(st *connectStream, id uuid.UUID) error {
	return st.Send(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_Terminate{
		Terminate: &gatewayv1.Terminate{SessionId: id.String(), Reason: "terminated"}}})
}
