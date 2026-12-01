package sshconnector

import "github.com/werbot/werbot/internal/gateway"

// pinned is the session's PDP held on one snapshot from its first use until
// release, so that the path evaluation and the decision of one op read the
// same snapshot (Ruling F1). Only the client reader of sftpproxy uses it,
// one op at a time.
type pinned struct {
	take func() gateway.SessionSnapshot
	cur  gateway.SessionSnapshot
}

// snap is the held snapshot, taken now when none is held.
func (p *pinned) snap() gateway.SessionSnapshot {
	if p.cur == nil {
		p.cur = p.take()
	}
	return p.cur
}

// release lets the next use take the snapshot current then.
func (p *pinned) release() { p.cur = nil }

func (p *pinned) Decide(r gateway.AccessRequest) gateway.Decision { return p.snap().Decide(r) }

func (p *pinned) Version() string { return p.snap().Version() }

func (p *pinned) QueryProfile(r gateway.AccessRequest) gateway.QueryProfile {
	return p.snap().QueryProfile(r)
}
