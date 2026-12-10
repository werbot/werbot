package gateway

import (
	"context"
	"slices"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// Gate is a module's session gate (sdk.SessionGate) as the pipeline calls
// it; the module host gates Applies on the feature's grant.
type Gate struct {
	Feature string
	Applies func(s sdkgw.Session) bool
	Admit   func(ctx context.Context, s sdkgw.Session, ctl sdkgw.GateControl) error
}

// AddGate adds g after the gates added before it; a nil Runtime ignores it.
func (rt *Runtime) AddGate(g Gate) {
	if rt == nil {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var all []Gate
	if cur := rt.gateList.Load(); cur != nil {
		all = slices.Clone(*cur)
	}
	all = append(all, g)
	rt.gateList.Store(&all)
}

// gates is the gates in the order added; nil, without an allocation, when
// there is none.
func (rt *Runtime) gates() []Gate {
	if rt == nil {
		return nil
	}
	if all := rt.gateList.Load(); all != nil {
		return *all
	}
	return nil
}

// gateSession is a copy of s for a gate: sdkSession without the secret.
func (p *Pipeline) gateSession(s *Session) sdkgw.Session {
	u := sdkgw.User{ID: s.User.ID, Login: s.User.Login}
	if a := s.User.Agent; a != nil {
		id := a.ID
		u.Agent = &id
	}
	return sdkgw.Session{ID: s.ID, Kind: string(s.Kind), User: u, Resource: p.sdkResource(s.Resource)}
}
