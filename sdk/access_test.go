package sdk

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestItemKinds pins the item kinds: modules store them (ee_review_item.kind).
func TestItemKinds(t *testing.T) {
	assert.Equal(t, []string{"binding", "team_member", "grant", "agent_sponsorship"},
		[]string{ItemBinding, ItemTeamMember, ItemGrant, ItemAgentSponsorship})
}
