package modules

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// AddPolicyContext registers pc with the access service, called for an
// organization while its feature is enforced there; its failures count in
// werbot_policy_context_errors_total{provider}.
func (m *module) AddPolicyContext(pc sdk.PolicyContext) {
	m.mustInit("AddPolicyContext")
	f := pc.Feature()
	if !slices.Contains(m.m.Features, f) {
		panic(fmt.Sprintf("sdk: policy context feature %q not in module %q", f, m.m.Name))
	}
	name := pc.Name()
	m.host.cfg.Access.AddPolicyContext(pc, func(ctx context.Context, orgID uuid.UUID) bool { return m.Grant(ctx, orgID, f).Enforce }, func() {
		m.host.cfg.Metrics.Counter("werbot_policy_context_errors_total", "Policy context providers that failed, panicked or timed out, by provider.",
			"provider", name).Inc()
	})
}
