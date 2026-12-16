package gateway

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// FilterSessionTimeout bounds the Session calls of all output filters of
// one session.
const FilterSessionTimeout = 10 * time.Second

// authorizeSession is authorizeGates, then authorizeFilters of the session
// it allowed: a refusal of the policy and of the gates comes first. Without
// an output filter added it asks none, without a call or an allocation.
func (p *Pipeline) authorizeSession(ctx context.Context, pol *Policy, req AccessRequest, r OpenRequest, typ connector.Type) (AccessRequest, []Gate, *Filter, error) {
	req, gates, err := p.authorizeGates(pol, req, r, typ)
	if err != nil || p.cfg.Runtime.filters() == nil {
		return req, gates, nil, err
	}
	f, err := p.authorizeFilters(ctx, req, r, typ, gates != nil)
	return req, gates, f, err
}

// authorizeFilters asks the output filters added for the session req opens
// with r: nil when none applies. A filtered session is restricted
// (RestrictAll; a gated one was checked already) and refused when it is a
// stream its connector cannot filter (ErrFilterUnsupported). A filter that
// fails is ErrFilterFailed.
func (p *Pipeline) authorizeFilters(ctx context.Context, req AccessRequest, r OpenRequest, typ connector.Type, gated bool) (*Filter, error) {
	fs, err := p.sessionFilters(ctx, p.cfg.Runtime.filters(), p.gateSession(&Session{Kind: r.Kind, User: req.User, Resource: req.Resource}))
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
// ErrFilterFailed, logged with the feature asked and the reason (error or
// timeout), without the module's text. A client that left meanwhile is the
// cause of ctx: no filter failed.
func (p *Pipeline) sessionFilters(ctx context.Context, all []OutputFilter, s sdkgw.Session) ([]sdk.SessionFilter, error) {
	tctx, cancel := context.WithTimeout(ctx, FilterSessionTimeout)
	defer cancel()
	type answer struct {
		fs      []sdk.SessionFilter
		feature string // of the filter that failed
	}
	done := make(chan answer, 1) // a filter that ignores ctx returns into it later
	var asking atomic.Value      // string: the feature of the filter asked now
	go func() {
		fs, feature := askFilters(tctx, all, s, &asking)
		done <- answer{fs, feature}
	}()
	var a answer
	reason := "error"
	select {
	case a = <-done:
		if a.feature == "" {
			return a.fs, nil
		}
	case <-tctx.Done():
		a.feature, _ = asking.Load().(string)
		reason = "timeout"
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	p.log.Warn("session: output filter failed before start", "feature", a.feature, "reason", reason, "resource", s.Resource.Name)
	return nil, ErrFilterFailed
}

// askFilters asks each filter of all for s, keeping the feature it asks in
// asking, and returns the filters that apply, or the feature of the first
// that failed.
func askFilters(ctx context.Context, all []OutputFilter, s sdkgw.Session, asking *atomic.Value) ([]sdk.SessionFilter, string) {
	var out []sdk.SessionFilter
	for _, f := range all {
		asking.Store(f.Feature)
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
