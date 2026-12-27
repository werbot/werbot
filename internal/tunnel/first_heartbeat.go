package tunnel

import (
	"context"
	"errors"
	"time"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// FirstHeartbeatTimeout is how long a new Connect stream may take to send its
// first heartbeat, which carries the gateway's version.
const FirstHeartbeatTimeout = 10 * time.Second

// admit registers the stream of g once its first heartbeat, which it returns
// unhandled, showed a version the server accepts. A refused stream was never
// registered and gets no snapshot.
func (hd *Handler) admit(ctx context.Context, st *connectStream, g Gateway) (*stream, *gatewayv1.Heartbeat, error) {
	first, err := hd.firstHeartbeat(ctx, st.Receive)
	if err != nil {
		return nil, nil, err
	}
	if err := hd.checkVersion(ctx, g, first); err != nil {
		return nil, nil, err
	}
	serial, _ := ctx.Value(serialKey).(string)
	s, err := hd.hub.register(g, serial)
	if err != nil {
		return nil, nil, err
	}
	// A revoke during the wait found no stream to close: check the instance
	// again, now that later ones do. In the database, not in the hub's cache,
	// which answers for a revoked instance until the notification arrives.
	if len(hd.authenticated(ctx, []*stream{s})) == 0 {
		hd.hub.unregister(s)
		return nil, nil, s.closeErr()
	}
	return s, first, nil
}

// firstHeartbeat waits for the first heartbeat of receive until
// FirstHeartbeatTimeout (or the shorter heartbeat timeout of the hub), the
// hub's shutdown or the end of ctx. Its goroutine ends with the stream.
func (hd *Handler) firstHeartbeat(ctx context.Context, receive func() (*gatewayv1.ConnectRequest, error)) (*gatewayv1.Heartbeat, error) {
	type result struct {
		hb  *gatewayv1.Heartbeat
		err error
	}
	got := make(chan result, 1)
	go func() {
		for {
			msg, err := receive()
			if hb := msg.GetHeartbeat(); hb != nil || err != nil {
				got <- result{hb, err}
				return
			}
		}
	}()
	select {
	case r := <-got:
		return r.hb, r.err
	case <-time.After(min(hd.hub.hbTimeout, FirstHeartbeatTimeout)):
		return nil, unavailable("heartbeat timeout")
	case <-hd.hub.ctx.Done():
		return nil, unavailable("shutdown")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// checkVersion refuses gateway versions the server does not accept. The heartbeat of such
// a gateway still tells which of its lost sessions it does not run any more: nothing else
// would, as long as it renews its certificate.
func (hd *Handler) checkVersion(ctx context.Context, g Gateway, hb *gatewayv1.Heartbeat) error {
	ctx, cancel := context.WithTimeout(ctx, hd.hub.hbTimeout) // so that its list is no older than that of an accepted one
	defer cancel()
	err := hd.d.Gateways.CheckVersion(ctx, g.OrgID, hb.GetVersion())
	if err == nil {
		return nil
	}
	if errors.Is(err, apperr.ErrFailedPrecondition) {
		hd.log.WarnContext(ctx, "tunnel: gateway version refused", "instance_id", g.InstanceID, "version", hb.GetVersion())
		if err := hd.d.Sessions.ForgetLost(ctx, g.OrgID, g.InstanceID, hd.activeSessions(g, hb)); err != nil {
			hd.log.WarnContext(ctx, "tunnel: settle sessions", "instance_id", g.InstanceID, "error", err)
		}
	}
	return hd.fail(ctx, "check gateway version", err)
}
