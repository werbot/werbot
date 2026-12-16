package modules

import (
	"fmt"
	"slices"

	"github.com/werbot/werbot/sdk"
)

// AddAuditSink adds k, of a feature of the module, to the audit sink
// registry.
func (m *module) AddAuditSink(k sdk.AuditSinkKind) {
	m.mustInit("AddAuditSink")
	if !slices.Contains(m.m.Features, k.Feature) {
		panic(fmt.Sprintf("sdk: audit sink feature %q not in module %q", k.Feature, m.m.Name))
	}
	if err := m.host.cfg.AuditSinks.Add(k); err != nil {
		panic(err.Error())
	}
}
