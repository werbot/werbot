package policy

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// AccessibleResources returns the resources userID may connect to (the first
// action of the type, port 0) from ip at the time at (zero: now), in snapshot
// order; a resource that needs a fresh second factor first is listed too. It evaluates one snapshot like CheckAccess: teams, country and the
// blocklist apply. A snapshot that fails to compile allows nothing.
func (s *Service) AccessibleResources(ctx context.Context, orgID, userID uuid.UUID, ip netip.Addr, at time.Time) ([]uuid.UUID, error) {
	v, err := s.read(ctx, orgID, subject{user: userID}, ip, at)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	err = s.eachResource(ctx, v, func(c check) {
		if Reachable(c.ps.Authorize(c.req)) {
			out = append(out, c.res.ID)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// listPlaces are the places of organizations with custom policies: for a list, which
// evaluates their conditions for each resource or tool, and for a decision on a command,
// which may be long; an organization has one of them.
var listPlaces = sqlclass.NewQueue(2, 1)

// listWait is how long a list or a decision waits for its place.
var listWait = 10 * time.Second

// errListBusy refuses what found no place in time.
var errListBusy = fmt.Errorf("busy, try again later: %w", apperr.ErrUnavailable)

// placed calls fn, which evaluates policies of orgID, unless ctx has ended. With custom
// policies it waits for one of the listPlaces first, at most listWait.
func placed(ctx context.Context, orgID uuid.UUID, custom bool, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !custom {
		return fn()
	}
	wait, cancel := context.WithTimeout(ctx, listWait)
	defer cancel()
	var err error
	if !listPlaces.Run(wait, orgID.String(), func() { err = fn() }) {
		return cmp.Or(ctx.Err(), errListBusy)
	}
	return err
}

// eachResource compiles v and calls fn for its resources of a registered type, in
// snapshot order, until ctx ends. It is one use of a place (placed).
func (s *Service) eachResource(ctx context.Context, v view, fn func(check)) error {
	return placed(ctx, v.snap.OrgID, len(v.snap.CustomPolicies) > 0, func() error {
		v.ps = s.compile(ctx, v.snap)
		for _, r := range v.snap.Resources {
			if err := ctx.Err(); err != nil {
				return err
			}
			if typ, ok := connector.Lookup(r.Type); ok {
				fn(v.on(r, typ))
			}
		}
		return nil
	})
}

// ClassAccess are the command classes an agent may run on a resource: alone
// (Allowed) or after an approval (Approval), in class order.
type ClassAccess struct {
	Allowed, Approval []string
}

// AgentResources returns the resources agentID may connect to for an exec
// or a query (the first action of the type, kind "exec", or "stream" for a
// type with a query action) from ip at the time at (zero: now) with the
// classes it may run there. The decision merges the sponsor
// and agent passes, so a resource the sponsor cannot reach is never listed.
// An agent missing from the snapshot is ErrNotFound; a snapshot that fails
// to compile allows nothing.
func (s *Service) AgentResources(ctx context.Context, orgID, agentID uuid.UUID, ip netip.Addr, at time.Time) (map[uuid.UUID]ClassAccess, error) {
	v, err := s.read(ctx, orgID, subject{agent: &agentID}, ip, at)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]ClassAccess{}
	err = s.eachResource(ctx, v, func(c check) {
		if r := c.operation(); c.ps.Authorize(r).Allow {
			out[c.res.ID] = classAccess(c.ps, r, c.typ)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// classAccess probes the exec or query action of typ with r for each class alone.
func classAccess(ps *PolicySet, r Request, typ connector.Type) ClassAccess {
	var out ClassAccess
	action, _, ok := operationAction(typ)
	if !ok {
		return out
	}
	r.Action = action
	for _, c := range shellclass.Classes() { // probed one by one
		r.Classes = []string{string(c)}
		d := ps.Authorize(r)
		switch {
		case d.Allow:
			out.Allowed = append(out.Allowed, string(c))
		case slices.Equal(d.Obligations, []string{ObligationApproval}):
			out.Approval = append(out.Approval, string(c))
		}
	}
	return out
}
