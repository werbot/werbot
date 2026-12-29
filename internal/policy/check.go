package policy

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// view is one state of the policy of an organization, read for one subject.
type view struct {
	snap Snapshot
	ps   *PolicySet // nil: not compiled, or the snapshot failed to compile: Authorize denies
	req  Request    // of the subject, its resource and action not set
}

// check is a request on a resource of a view before its action is set.
type check struct {
	view
	res SnapshotResource
	typ connector.Type
}

// read loads the snapshot of orgID for requests of sub from ip at the time at
// (zero: now); compile makes it decide.
func (s *Service) read(ctx context.Context, orgID uuid.UUID, sub subject, ip netip.Addr, at time.Time) (view, error) {
	snap, blocked, err := s.load(ctx, orgID, ip)
	if err != nil {
		return view{}, err
	}
	user, err := sub.sponsor(snap)
	if err != nil {
		return view{}, err
	}
	teams, err := s.deps.Teams.UserTeams(ctx, orgID, user)
	if err != nil {
		return view{}, err
	}
	return view{snap: snap, req: Request{UserID: user, AgentID: sub.agent, TeamIDs: teams,
		IP: ip, Country: s.Country(ip), Time: at, IPBlocked: blocked}}, nil
}

// compile is the compiled snapshot; nil, which denies, when it does not compile.
func (s *Service) compile(ctx context.Context, snap Snapshot) *PolicySet {
	ps, _, err := Compile(snap)
	if err != nil {
		s.deps.Logger.ErrorContext(ctx, "policy: compile snapshot", "org_id", snap.OrgID, "err", err)
	}
	return ps
}

// prepare loads and compiles the snapshot of orgID for a request of sub on
// resourceID from ip at the time at (zero: now) with the first action of the
// resource type.
func (s *Service) prepare(ctx context.Context, orgID uuid.UUID, sub subject, resourceID uuid.UUID, ip netip.Addr, at time.Time) (check, error) {
	v, err := s.read(ctx, orgID, sub, ip, at)
	if err != nil {
		return check{}, err
	}
	c, err := v.locate(resourceID)
	if err != nil {
		return check{}, err
	}
	c.ps = s.compile(ctx, v.snap)
	return c, nil
}

// locate is the check of resourceID in v.
func (v view) locate(resourceID uuid.UUID) (check, error) {
	i := slices.IndexFunc(v.snap.Resources, func(r SnapshotResource) bool { return r.ID == resourceID })
	if i < 0 {
		return check{}, fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	}
	res := v.snap.Resources[i]
	typ, ok := connector.Lookup(res.Type)
	if !ok {
		return check{}, fmt.Errorf("resource type %q is not registered: %w", res.Type, apperr.ErrFailedPrecondition)
	}
	return v.on(res, typ), nil
}

// on is the check of res, of type typ, with the first action of the type.
func (v view) on(res SnapshotResource, typ connector.Type) check {
	c := check{view: v, res: res, typ: typ}
	c.req.ResourceID, c.req.Action = res.ID, typ.Actions[0]
	return c
}

// operation is the request of c to connect for an exec or a query: with the kind of the session.
func (c check) operation() Request {
	r := c.req
	_, kind, _ := operationAction(c.typ)
	r.Kind = string(kind)
	return r
}
