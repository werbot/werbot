package modules

import (
	"fmt"
	"slices"

	"github.com/werbot/werbot/sdk"
)

// AddApprovalRule registers r with the access service, available while its
// feature is enforced; the grant is read on every lookup.
func (m *module) AddApprovalRule(r sdk.ApprovalRule) {
	m.mustInit("AddApprovalRule")
	f := r.Feature()
	if !slices.Contains(m.m.Features, f) {
		panic(fmt.Sprintf("sdk: approval rule feature %q not in module %q", f, m.m.Name))
	}
	m.host.cfg.Access.AddRule(r, func() bool { return m.License(f).Enforce })
}

// AddApprovalHook registers hk with the access service, called while the
// module grant is enforced.
func (m *module) AddApprovalHook(hk sdk.ApprovalHook) {
	m.mustInit("AddApprovalHook")
	m.host.cfg.Access.AddHook(hk, func() bool { return m.grant().Enforce })
}

// AddApprovalChannel registers the kind of ch with the access service, so
// votes through it need chat approval whatever the grant, keeps ch for the
// notify.channel worker and marks the module queue as needed for the
// deliveries.
func (m *module) AddApprovalChannel(ch sdk.ApprovalChannel) {
	m.mustInit("AddApprovalChannel")
	if f := ch.Feature(); !slices.Contains(m.m.Features, f) {
		panic(fmt.Sprintf("sdk: approval channel feature %q not in module %q", f, m.m.Name))
	}
	m.host.cfg.Access.AddChannelKind(ch.Kind())
	m.host.channels[ch.Kind()] = channel{ch: ch, m: m}
	m.bg.workers = true
}

// Approvals is the approval service of the core.
func (m *module) Approvals() sdk.Approvals { return m.host.cfg.Access.Approvals() }
