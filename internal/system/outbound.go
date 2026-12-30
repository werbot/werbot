package system

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// outbound says whether this server is held. Of a held one the owners and admins of an
// organization, but not support, learn how long their gateways can come back, and
// instance admins why it is held. Only they see addresses, nobody the other marks.
func (s *Service) outbound(ctx context.Context, p principal.Principal) (*werbotv1.Outbound, error) {
	if s.cfg.Outbound == nil {
		return nil, nil //nolint:nilnil // no field in the answer
	}
	held, st := s.cfg.Outbound()
	out := &werbotv1.Outbound{Stopped: held}
	if st == nil {
		return out, nil
	}
	var err error
	if held && p.Manager() && p.SupportRequestID == nil {
		if out.Gateways, err = s.gatewayReturn(ctx, st, &p.OrgID); err != nil {
			return nil, err
		}
	}
	if !p.InstanceAdmin {
		return out, nil
	}
	in := &werbotv1.Installation{Address: st.Now.Address, ClusterUnchecked: st.ClusterUnread}
	if held {
		in.Reason, in.Unconfirmed, in.Changed = st.Held, st.Unconfirmed, st.Changed
		in.ConfirmedAddress, in.StoppedSince = st.Recorded.Address, timestamppb.New(st.Since)
		if in.Gateways, err = s.gatewayReturn(ctx, st, nil); err != nil {
			return nil, err
		}
	}
	out.Installation = in
	return out, nil
}

// gatewayReturn is about the gateways of org on other hosts, nil: of all organizations.
// It is nil when none of them had a valid certificate at the stop.
func (s *Service) gatewayReturn(ctx context.Context, st *Standing, org *uuid.UUID) (*werbotv1.GatewayReturn, error) {
	until, expired, err := s.cfg.GatewaysLeft(ctx, st.Since, org)
	if err != nil || until.IsZero() && expired == 0 {
		return nil, err
	}
	g := &werbotv1.GatewayReturn{Expired: expired, HostChanged: st.HostChanged()}
	if !until.IsZero() {
		g.Until = timestamppb.New(until)
	}
	return g, nil
}
