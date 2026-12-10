package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/werbot/werbot/internal/connector"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// GateDecisionTimeout bounds the first decision of the gates of a session:
// each must start it or have it wait.
const GateDecisionTimeout = 20 * time.Second

// ErrGateDenied is a session a gate refused before it started.
var ErrGateDenied = errors.New("session gate denied")

// GateError is a refusal of a gate; the user reads Text.
type GateError struct{ Text string }

func (e *GateError) Error() string { return e.Text }

// Is reports ErrGateDenied: every GateError is a refusal of a gate.
func (e *GateError) Is(target error) bool { return target == ErrGateDenied }

// Texts of a gate refusal the core makes.
const (
	gateFailedText  = "session gate failed"
	gateTimeoutText = "session gate timed out"
)

// endGateDenied ends a started session a gate refused.
const endGateDenied = "gate_denied"

// gates is the gates that apply to s, asked with a copy of s without its
// secret; nil, without an allocation, when no gate is added. A panic of
// Applies counts as applying: the gate's Admit decides.
func (p *Pipeline) gates(s *Session) []Gate {
	all := p.cfg.Runtime.gates()
	if all == nil {
		return nil
	}
	gs := p.gateSession(s)
	var out []Gate
	for _, g := range all {
		if applies(g, gs) {
			out = append(out, g)
		}
	}
	return out
}

func applies(g Gate, s sdkgw.Session) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	return g.Applies(s)
}

// authorizeGates is authorizeShell, then the gates of the session it
// allowed: a refusal of the policy comes first. With any gate the session
// is restricted (RestrictAll) and refused when r asks what that forbids.
func (p *Pipeline) authorizeGates(pol *Policy, req AccessRequest, r OpenRequest, typ connector.Type) (AccessRequest, []Gate, error) {
	req, err := p.authorizeShell(pol, req, r, typ)
	if err != nil || p.cfg.Runtime.gates() == nil {
		return req, nil, err
	}
	gates := p.gates(&Session{Kind: r.Kind, User: req.User, Resource: req.Resource, Command: r.Command})
	if gates == nil {
		return req, nil, nil
	}
	if err := restrict(r, typ, RestrictAll); err != nil {
		p.deniedByGate("restricted")
		return req, nil, err
	}
	return req, gates, nil
}

// admitSession restricts a gated s (RestrictAll) and runs its gates
// (admit) before any credential is issued. A refusal tells a stream accepted early (GateNotifier) and
// ends s gate_denied, or closed when its client left.
func (p *Pipeline) admitSession(ctx context.Context, s *Session) error {
	if s.gates == nil {
		return nil
	}
	c, _ := LookupConnector(s.Resource.Type)
	s.Restrictions = RestrictAll
	g, err := p.admit(ctx, s, c, s.gates)
	if err == nil {
		s.gate = g
		return nil
	}
	reason := "closed"
	if ge, ok := errors.AsType[*GateError](err); ok {
		reason = endGateDenied
		p.gateDenied(ge)
		refuseStream(ctx, s, c, ge.Text)
	}
	p.finish(context.Background(), s, reason)
	return err
}

// refuseStream refuses a stream its connector accepted (GateNotifier) with
// msg; any other session is told by its front.
func refuseStream(ctx context.Context, s *Session, c Connector, msg string) {
	if n, ok := c.(GateNotifier); ok && s.Kind == KindStream && s.Stream != nil {
		_ = n.GateRefuse(ctx, s, msg)
	}
}

// gateDenied counts a refusal of the gates by reason: timeout, error or
// denied (a gate's Terminate).
func (p *Pipeline) gateDenied(ge *GateError) {
	reason := "denied"
	switch ge.Text {
	case gateTimeoutText:
		reason = "timeout"
	case gateFailedText:
		reason = "error"
	}
	p.deniedByGate(reason)
}

func (p *Pipeline) deniedByGate(reason string) {
	p.cfg.Metrics.Counter("werbot_gateway_gate_denied_total", "Sessions refused by session gates and their restrictions, by reason.",
		"reason", reason).Inc()
}

// admit starts the Admit of every gate on s and waits for their first
// decision: each starts s or has it wait, within GateDecisionTimeout. A
// Terminate, an error, a panic or a return before Start refuses s with a
// *GateError; so does a gate that does not decide in time.
func (p *Pipeline) admit(ctx context.Context, s *Session, c Connector, gates []Gate) (*gateRun, error) {
	g := newGateRun(ctx, len(gates), canWait(s, c))
	g.end = func(cause error) { p.active.cancel(s.ID, cause) } // tracked from open on
	g.holdIdle = func() func() { return p.active.hold(s.ID) }
	p.active.gated(s.ID, g)
	gs := p.gateSession(s)
	for i, gt := range gates {
		go g.run(i, gt, gs, func(err error) {
			p.log.Warn("session: gate failed", "session_id", s.ID, "feature", gt.Feature, "error", err)
		})
	}
	t := time.NewTimer(GateDecisionTimeout)
	defer t.Stop()
	select {
	case <-g.decided:
	case <-t.C:
		g.refuse(&GateError{Text: gateTimeoutText})
	case <-ctx.Done():
	}
	err := context.Cause(ctx) // a client that left is no refusal of a gate
	if err == nil {
		err = g.refusal()
	}
	if err != nil {
		g.stop()
		return nil, err
	}
	return g, nil
}

// canWait reports whether the client of s can be shown a wait: a
// terminal, or a stream its connector accepted before the start
// (PreSession) and can tell to wait (GateNotifier).
func canWait(s *Session, c Connector) bool {
	if s.Kind == KindTerminal {
		return true
	}
	_, ok := c.(GateNotifier)
	return ok && s.Kind == KindStream && s.Stream != nil
}
