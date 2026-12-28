package gateway

import (
	"context"
	"slices"

	"github.com/google/uuid"
)

// decide authenticates the user of r and asks the PDP whether they may open
// it: the resource must exist and, for a stream or datagram, the target must be
// one of its endpoints. The request it decided comes back with an error too, so
// the denial names the user once known. known, if given, is told the user before the
// PDP is asked: a second factor may take minutes, and an error of known ends it here.
func (p *Pipeline) decide(ctx context.Context, r OpenRequest, known func(User) error) (pol *Policy, req AccessRequest, host string, err error) {
	if pol = p.ctl.Policy(); pol == nil || !p.ctl.Connected() {
		return nil, req, "", ErrNotReady
	}
	var reused, ok bool
	if req.User, reused, err = p.user(ctx, r); err != nil {
		return nil, AccessRequest{}, "", controlErr(err)
	}
	if known != nil {
		if err = known(req.User); err != nil {
			return nil, req, "", err
		}
	}
	req.IP, req.Kind, req.CLISessionID = r.ClientIP, r.Kind, r.cliSession()
	// The handshake's teams may predate pol, which stamps the session: take pol's.
	if reused {
		if req.User, ok = pol.withTeams(req.User); !ok {
			return nil, req, "", ErrDenied
		}
	}
	if req.Resource, ok = pol.requested(r); !ok {
		return nil, req, "", ErrDenied
	}
	if host, req.Port, err = p.target(req.Resource, r); err != nil {
		return nil, req, "", err
	}
	if err := p.authorize(ctx, pol, &req, r); err != nil {
		return nil, req, "", err
	}
	return pol, req, host, nil
}

// requested is the resource r names; a child's is its parent's, whatever its
// name is now.
func (p *Policy) requested(r OpenRequest) (Resource, bool) {
	if r.parent != nil {
		return p.resourceByID(r.parent.req.Resource.ID)
	}
	return p.Resource(r.Resource)
}

// cliSession is the CLI session r comes from: the one of the user's certificate,
// of the app session or of the parent; uuid.Nil: none.
func (r OpenRequest) cliSession() uuid.UUID {
	switch {
	case r.Identity.Cert != nil:
		return r.Identity.Cert.CLISessionID
	case r.app != nil:
		return r.app.CLISessionID
	case r.parent != nil:
		return r.parent.req.CLISessionID
	}
	return uuid.Nil
}

// servable checks that this gateway can serve r on res, after the PDP: only
// an allowed user learns that the spool is full. A child is served by the
// connector of its parent, whose kinds do not name it. The host guard runs on
// the host a TargetDialer dials; an approval keeps it, since the recheck refuses
// a changed config.
func (p *Pipeline) servable(ctx context.Context, r OpenRequest, res Resource, host string, recorded bool) error {
	if recorded && (p.spool.Total() >= p.cfg.SpoolMax || !p.spool.Writable()) {
		return ErrSpoolMax
	}
	c, ok := LookupConnector(res.Type)
	if !ok {
		return ErrUnsupportedType
	}
	if r.parent == nil && !slices.Contains(c.Kinds(), r.Kind) {
		return ErrUnsupportedKind
	}
	if portTokenMissing(c, r, res) {
		return errNoPortToken
	}
	if _, dials := c.(TargetDialer); dials {
		return p.guard.allowHost(ctx, dialHost(res, host))
	}
	return nil
}
