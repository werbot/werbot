package tunnel

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// stream is one open Connect stream: a one-snapshot and a one-pool-list
// mailbox (a newer value replaces an unsent one) and a close signal from the hub.
type stream struct {
	gw     Gateway
	serial string
	wake   chan struct{} // capacity 1
	done   chan struct{}
	ctl    chan ctlMsg // control messages, capacity ControlQueueSize

	mu      sync.Mutex
	pending *gatewayv1.Snapshot
	pool    *gatewayv1.PoolInstances
	gen     uint64 // newest build generation offered
	err     error  // why the hub closed the stream
}

// offer puts snap in the mailbox unless a newer build was already offered.
func (s *stream) offer(snap *gatewayv1.Snapshot, gen uint64) {
	s.mu.Lock()
	if gen < s.gen {
		s.mu.Unlock()
		return
	}
	s.gen, s.pending = gen, snap
	s.mu.Unlock()
	s.signal()
}

// offerPool puts the pool list in the mailbox; the Connect loop sends it.
func (s *stream) offerPool(p *gatewayv1.PoolInstances) {
	s.mu.Lock()
	s.pool = p
	s.mu.Unlock()
	s.signal()
}

func (s *stream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// take empties the mailbox.
func (s *stream) take() (*gatewayv1.Snapshot, *gatewayv1.PoolInstances) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, pool := s.pending, s.pool
	s.pending, s.pool = nil, nil
	return snap, pool
}

// close ends the stream with err; the first call wins.
func (s *stream) close(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
		close(s.done)
	}
}

func (s *stream) closeErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Connect sends the pool snapshot at once and after every change, the pool's
// online instances after the first snapshot and on every Run tick, and takes
// heartbeats. It ends with CodeUnavailable on max age ("rebalance"), silence
// ("heartbeat timeout") or hub shutdown ("shutdown").
func (hd *Handler) Connect(ctx context.Context, st *connect.BidiStream[gatewayv1.ConnectRequest, gatewayv1.ConnectResponse]) error {
	g, err := caller(ctx)
	if err != nil {
		return err
	}
	serial, _ := ctx.Value(serialKey).(string)
	s, err := hd.hub.register(g, serial)
	if err != nil {
		return err
	}
	defer hd.hub.unregister(s)
	hd.streams.Add(1)
	defer hd.streams.Add(-1)

	// Registered first: a change during this build gets a newer generation.
	gen := hd.hub.gen.Add(1)
	snap, err := hd.newSnapshot(ctx, g.OrgID, g.ID)
	if err != nil {
		return hd.fail(ctx, "build snapshot", err)
	}
	s.offer(snap, gen)
	hd.offerPool(ctx, g.ID, []*stream{s})

	var lastBeat atomic.Int64
	lastBeat.Store(time.Now().UnixNano())
	received := make(chan error, 1)
	go func() { received <- hd.receive(ctx, st, s, &lastBeat) }()

	maxAge := time.Duration(float64(hd.hub.maxAge) * (1 + StreamMaxAgeJitter*(2*rand.Float64()-1))) //nolint:gosec // jitter, not security
	age := time.NewTimer(maxAge)
	defer age.Stop()
	beat := time.NewTimer(hd.hub.hbTimeout)
	defer beat.Stop()
	var ctl chan ctlMsg // read once the first snapshot was sent
	for {
		select {
		case <-s.wake:
			snap, pool := s.take()
			if snap != nil {
				if err := st.Send(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_Snapshot{Snapshot: snap}}); err != nil {
					return err
				}
				hd.pushes.Inc()
				if ctl == nil {
					ctl = s.ctl
					if err := hd.resend(ctx, st, g); err != nil {
						return err
					}
				}
			}
			if pool != nil {
				if err := st.Send(&gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_PoolInstances{PoolInstances: pool}}); err != nil {
					return err
				}
			}
		case m := <-ctl:
			if err := hd.sendControl(ctx, st, g, m); err != nil {
				return err
			}
		case <-s.done:
			return s.closeErr()
		case <-age.C:
			return unavailable("rebalance")
		case <-beat.C:
			idle := time.Since(time.Unix(0, lastBeat.Load()))
			if idle >= hd.hub.hbTimeout {
				return unavailable("heartbeat timeout")
			}
			beat.Reset(hd.hub.hbTimeout - idle)
		case err := <-received:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// receive handles heartbeats until the gateway closes its side.
func (hd *Handler) receive(ctx context.Context, st *connect.BidiStream[gatewayv1.ConnectRequest, gatewayv1.ConnectResponse], s *stream, lastBeat *atomic.Int64) error {
	for {
		msg, err := st.Receive()
		if err != nil {
			return err
		}
		if hb := msg.GetHeartbeat(); hb != nil {
			lastBeat.Store(time.Now().UnixNano())
			hd.heartbeat(ctx, s, hb)
		}
	}
}

// heartbeat marks the instance alive, ends its sessions the gateway no
// longer reports and stores the counters, denials and probe results it
// carries; a deleted instance loses its stream, a failed store only logs.
func (hd *Handler) heartbeat(ctx context.Context, s *stream, hb *gatewayv1.Heartbeat) {
	g := s.gw
	if err := hd.d.Gateways.Heartbeat(ctx, g.InstanceID, hb.GetVersion(), hb.GetConnectors(), hb.GetModules()); err != nil {
		hd.log.Warn("tunnel: heartbeat", "instance_id", g.InstanceID, "error", err)
		if revoked(err) {
			s.close(authError(err))
			return
		}
	}
	active := make([]uuid.UUID, 0, len(hb.GetActiveSessionIds()))
	for _, v := range hb.GetActiveSessionIds() {
		id, err := uuid.Parse(v)
		if err != nil {
			hd.log.Warn("tunnel: heartbeat with a malformed session id", "instance_id", g.InstanceID)
			continue
		}
		active = append(active, id)
	}
	if _, err := hd.d.Sessions.EndMissing(ctx, g.OrgID, g.InstanceID, active, "gateway_lost"); err != nil {
		hd.log.Warn("tunnel: end missing sessions", "instance_id", g.InstanceID, "error", err)
	}
	if cs := heartbeatCounters(hb.GetCounters()); len(cs) > 0 {
		if err := hd.d.Sessions.UpdateCounters(ctx, g.OrgID, g.InstanceID, cs); err != nil {
			hd.log.Warn("tunnel: update session counters", "instance_id", g.InstanceID, "error", err)
		}
	}
	if len(hb.GetDenials()) > 0 {
		ds := make([]Denial, len(hb.GetDenials()))
		for i, d := range hb.GetDenials() {
			ds[i] = denialOf(d)
		}
		if err := hd.d.Sessions.Deny(ctx, g.OrgID, ds); err != nil {
			hd.log.Warn("tunnel: store denials", "instance_id", g.InstanceID, "error", err)
		}
	}
	hs, dropped := heartbeatHealth(hb.GetHealth())
	if dropped > 0 {
		hd.log.Debug("tunnel: dropped probe results without a valid checked_at", "instance_id", g.InstanceID, "count", dropped)
	}
	if len(hs) > 0 {
		if err := hd.d.Health.ReportHealth(ctx, g.OrgID, g.InstanceID, hs); err != nil {
			hd.log.Warn("tunnel: store resource health", "instance_id", g.InstanceID, "error", err)
		}
	}
}

func heartbeatCounters(in []*gatewayv1.SessionCounters) []Counters {
	out := make([]Counters, 0, len(in))
	for _, c := range in {
		if id, err := uuid.Parse(c.GetSessionId()); err == nil {
			out = append(out, countersOf(id, c))
		}
	}
	return out
}

func countersOf(id uuid.UUID, c *gatewayv1.SessionCounters) Counters {
	return Counters{SessionID: id, BytesUp: c.GetBytesUp(), BytesDown: c.GetBytesDown(),
		DatagramsUp: c.GetDatagramsUp(), DatagramsDown: c.GetDatagramsDown()}
}

// denialOf converts d; an empty or invalid user id, session id, agent run id,
// client IP or time stays unset.
func denialOf(d *gatewayv1.Denial) Denial {
	out := Denial{KeyFingerprint: d.GetKeyFingerprint(), Resource: d.GetResource(), Kind: d.GetKind(),
		Target: d.GetTarget(), Reason: d.GetReason(), Classes: d.GetClasses(), Paths: d.GetPaths(), Reasons: d.GetReasons(),
		UserID: validID(d.GetUserId()), SessionID: validID(d.GetSessionId()), AgentRunID: validID(d.GetAgentRunId())}
	if ip, err := netip.ParseAddr(d.GetClientIp()); err == nil {
		out.ClientIP = ip.Unmap()
	}
	if d.GetAt().CheckValid() == nil {
		out.At = d.GetAt().AsTime()
	}
	return out
}

// validID is s as an id; nil when s is empty or invalid.
func validID(s string) *uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}

// heartbeatHealth converts the probe results and counts the dropped ones:
// a result without a valid time cannot be ordered against stored ones. For
// the same reason an agent_readonly check without a valid time is left out.
func heartbeatHealth(in []*gatewayv1.ResourceHealth) (out []ResourceHealth, dropped int) {
	for _, h := range in {
		id, err := uuid.Parse(h.GetResourceId())
		if err != nil || h.GetCheckedAt().CheckValid() != nil {
			dropped++
			continue
		}
		r := ResourceHealth{ResourceID: id, OK: h.GetOk(), Error: h.GetError(), CheckedAt: h.GetCheckedAt().AsTime(),
			Warnings: h.GetWarnings(), Version: h.GetVersion()}
		if h.GetAgentReadonlyCheckedAt().CheckValid() == nil {
			r.AgentReadonlyStatus, r.AgentReadonlyDetail = h.GetAgentReadonlyStatus(), h.GetAgentReadonlyDetail()
			r.AgentReadonlyVersion, r.AgentReadonlyCheckedAt = h.GetAgentReadonlyVersion(), h.GetAgentReadonlyCheckedAt().AsTime()
		}
		out = append(out, r)
	}
	return out, dropped
}
