package gateway

import (
	"context"
	"time"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// FilterSessionTimeout bounds the Session calls of all output filters of
// one session.
const FilterSessionTimeout = 10 * time.Second

// authorizeSession is authorizeGates, then authorizeFilters of the session
// it allowed: a refusal of the policy and of the gates comes first.
func (p *Pipeline) authorizeSession(ctx context.Context, pol *Policy, req AccessRequest, r OpenRequest, typ connector.Type) (AccessRequest, []Gate, *Filter, error) {
	req, gates, err := p.authorizeGates(pol, req, r, typ)
	if err != nil {
		return req, nil, nil, err
	}
	f, err := p.authorizeFilters(ctx, req, r, typ, gates != nil)
	return req, gates, f, err
}

// authorizeFilters asks the output filters for the session req opens with
// r: nil, without a call or an allocation, when no filter is added or none
// applies. A filtered session is restricted (RestrictAll; a gated one was
// checked already) and refused when it is a stream its connector cannot
// filter (ErrFilterUnsupported). A filter that fails is ErrFilterFailed.
func (p *Pipeline) authorizeFilters(ctx context.Context, req AccessRequest, r OpenRequest, typ connector.Type, gated bool) (*Filter, error) {
	all := p.cfg.Runtime.filters()
	if all == nil {
		return nil, nil
	}
	fs, err := p.sessionFilters(ctx, all, p.gateSession(&Session{Kind: r.Kind, User: req.User, Resource: req.Resource}))
	if err != nil || fs == nil {
		return nil, err
	}
	if !gated {
		if err := restrict(r, typ, RestrictAll); err != nil {
			return nil, err
		}
	}
	if r.Kind != KindTerminal && r.Kind != KindExec && !filtersOutput(req.Resource.Type) {
		return nil, ErrFilterUnsupported
	}
	return NewFilter(fs...), nil
}

// filtersOutput reports whether the connector of typ filters its output.
func filtersOutput(typ string) bool {
	c, _ := LookupConnector(typ)
	_, ok := c.(FiltersOutput)
	return ok
}

// sessionFilters asks every filter of all, in order, for s within
// FilterSessionTimeout; an error, a panic or no answer in time is
// ErrFilterFailed, logged without the module's text.
func (p *Pipeline) sessionFilters(ctx context.Context, all []OutputFilter, s sdkgw.Session) ([]sdk.SessionFilter, error) {
	ctx, cancel := context.WithTimeout(ctx, FilterSessionTimeout)
	defer cancel()
	type answer struct {
		fs      []sdk.SessionFilter
		feature string // of the filter that failed
	}
	done := make(chan answer, 1) // a filter that ignores ctx returns into it later
	go func() {
		fs, feature := askFilters(ctx, all, s)
		done <- answer{fs, feature}
	}()
	var a answer
	select {
	case a = <-done:
		if a.feature == "" {
			return a.fs, nil
		}
	case <-ctx.Done():
	}
	p.log.Warn("session: output filter failed before start", "feature", a.feature, "resource", s.Resource.Name)
	return nil, ErrFilterFailed
}

// askFilters asks each filter of all for s and returns the filters that
// apply, or the feature of the first that failed.
func askFilters(ctx context.Context, all []OutputFilter, s sdkgw.Session) ([]sdk.SessionFilter, string) {
	var out []sdk.SessionFilter
	for _, f := range all {
		sf, err := askFilter(ctx, f, s)
		if err != nil {
			return nil, f.Feature
		}
		if sf != nil {
			out = append(out, sf)
		}
	}
	return out, ""
}

// askFilter calls f.Session; a panic is an error.
func askFilter(ctx context.Context, f OutputFilter, s sdkgw.Session) (sf sdk.SessionFilter, err error) {
	defer func() {
		if recover() != nil {
			sf, err = nil, ErrFilterFailed
		}
	}()
	return f.Session(ctx, s)
}
