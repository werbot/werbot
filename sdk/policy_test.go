package sdk

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOutcome(t *testing.T) {
	assert.Equal(t, "allow", Outcome(Decision{Allow: true, Reasons: []string{"binding:x"}}))
	assert.Equal(t, "deny", Outcome(Decision{Reasons: []string{"rule:network:x"}}))
	assert.Equal(t, "obligation:approval,mfa", Outcome(Decision{Obligations: []string{"mfa", "approval"}}))
	assert.Equal(t, "allow", Outcome(Decision{Allow: true, Obligations: []string{"mfa"}}), "an allow has no obligation to meet")
}

// TestPolicyNames pins the names modules store or send (draft kinds, ops, directions).
func TestPolicyNames(t *testing.T) {
	assert.Equal(t, []string{"custom_policy", "command_rule", "mfa_rule", "resource_rules", "binding"},
		[]string{PolicyDraftCustom, PolicyDraftCommandRule, PolicyDraftMFARule, PolicyDraftResourceRules, PolicyDraftBinding})
	assert.Equal(t, []string{"connect", "exec", "query"}, []string{OpConnect, OpExec, OpQuery})
	assert.Equal(t, []string{"became_allowed", "became_denied", "obligations_changed"}, []string{BecameAllowed, BecameDenied, ObligationsChanged})
	assert.Equal(t, "inactive", ReasonInactive)
}
